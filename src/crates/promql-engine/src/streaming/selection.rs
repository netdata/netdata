// SPDX-License-Identifier: GPL-3.0-or-later
//! A stored selector and its pointwise consumers on one prepared clock.

use super::*;
use crate::{
    pointwise::PointwiseFunction,
    query_scopes::Traversal,
    result::OwnedValue,
    storage::LabelsRef,
    streaming::selector::{SelectorPoint, SelectorSchedule, open_clock_member, scan_projected},
};

pub(in crate::execution) struct SelectionPlan {
    selector: NodeId,
    root: SeriesRoot,
    schedule: SelectorSchedule,
    invariant_output: Option<Grid>,
    request_maps: usize,
    offset_ms: i64,
    clock_values: bool,
    smoothed: bool,
    labels: LabelProjection,
    statistics_only: bool,
    maps: AccountedVec<Map>,
}

enum SelectionTarget {
    Direct,
    Staged(ProductiveTick),
    Missing(MissingTicks),
}

struct SelectionOutput<'a, S> {
    plan: &'a SelectionPlan,
    labels: SeriesLabels<'a>,
    progress: PrimaryProgress<'a>,
    control: &'a Control,
    account: &'a QueryAccounting,
    sink: &'a mut S,
    effects: MapEffects<'a>,
    target: SelectionTarget,
}

impl<S: OutputSink> SelectionOutput<'_, S> {
    fn emit<'l>(
        &mut self,
        ordinal: usize,
        series: &impl Series,
        labels: impl FnOnce() -> Result<LabelsRef<'l>, ExecutionError>,
        lookup_ms: i64,
        mut sample: SelectorPoint<'_>,
        units: u64,
    ) -> Result<(), ExecutionError> {
        self.progress.add(units);
        let time_ms = lookup_ms + self.plan.offset_ms;
        if !self.plan.clock_values {
            sample.time_ms = time_ms;
        }
        let Some(value) = self.effects.apply(sample, time_ms, ordinal, |vector| {
            self.labels
                .metric_at(series, vector, self.control, self.account)
        })?
        else {
            return Ok(());
        };
        match &mut self.target {
            SelectionTarget::Missing(missing) => {
                return Ok(missing.present(time_ms, self.control, self.account)?);
            }
            SelectionTarget::Staged(tick) => {
                let value = match self.plan.maps[..self.plan.request_maps].last() {
                    // A request timestamp needs only the presence of the completed child.
                    Some(Map::Function(PointwiseFunction::Timestamp)) => OwnedValue::Float(0.0),
                    Some(_) => match value.as_ref() {
                        SampleValueRef::Float(number) => OwnedValue::Float(number),
                        _ => return Ok(()), // Calendar functions ignore histograms.
                    },
                    None => value.into_owned(self.control, self.account)?,
                };
                tick.push(ordinal, value);
                return Ok(());
            }
            SelectionTarget::Direct => {}
        }
        scheduled_output::emit_point(
            self.sink,
            ordinal,
            labels()?,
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

    fn finish<Q: QueryProvider>(
        self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        labels: SeriesLabels<'_>,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        self.effects.finish(notes)?;
        let (control, account) = (self.control, self.account);
        if let SelectionTarget::Staged(tick) = &self.target {
            tick.check_before(catalog, self.plan.selector, control, account)?;
        }
        if let Some(grid) = self.plan.invariant_output {
            let copies = grid.steps().expect("activated output grid");
            account.queryable_samples(crate::statistics::repeated_units(
                self.progress.units(),
                copies,
                account,
            ));
        }
        match self.target {
            SelectionTarget::Missing(missing) => {
                missing.publish(query, false, self.sink, control, account)
            }
            SelectionTarget::Staged(tick) => {
                let first = self.plan.schedule.start_ms + self.plan.offset_ms;
                let grid = self.plan.invariant_output.unwrap_or(Grid {
                    start_ms: first,
                    end_ms: first,
                    interval_ms: self.plan.schedule.step_ms,
                });
                let maps = &self.plan.maps[..self.plan.request_maps];
                if maps.is_empty() {
                    return tick.publish(
                        catalog,
                        self.plan.selector,
                        labels,
                        grid,
                        self.sink,
                        control,
                        account,
                    );
                }
                let mut effects = MapEffects::new(maps, query, control, account);
                tick.publish_with(
                    catalog,
                    self.plan.selector,
                    labels,
                    grid,
                    self.sink,
                    control,
                    account,
                    |ordinal, series, point| {
                        effects.apply(point.into(), point.time_ms, ordinal, |vector| {
                            labels.metric_at(series, vector, control, account)
                        })
                    },
                )?;
                effects.finish(notes)?;
                Ok(())
            }
            SelectionTarget::Direct => Ok(()),
        }
    }
}

impl SelectionPlan {
    fn moving_smooth(
        schedule: SelectorSchedule,
        span: i64,
        lookback_ns: i64,
        statistics_only: bool,
    ) -> Option<(MovingScan, crate::streaming::MatrixInterval)> {
        let lookback = schedule.lookback_ms;
        let width = lookback.checked_mul(2)?;
        let lower_ms = schedule.start_ms.checked_sub(lookback)?;
        let first = schedule.start_ms.checked_add(lookback)?;
        let last = schedule.end_ms.checked_add(lookback)?;
        last.checked_add(schedule.step_ms)?;
        // smoothSeries uses one span-wide buffer, including the gaps between disjoint windows.
        span.checked_add(width)?;
        let interval = crate::streaming::MatrixInterval {
            lower_ms,
            end_ms: first,
            seek_ms: lower_ms.checked_sub(span)?,
        };
        let scan = MovingScan {
            ticks: TimeBounds {
                start_ms: first,
                end_ms: last,
            },
            schedule: WindowSchedule {
                step_ms: schedule.step_ms,
                width,
                range_ns: lookback_ns,
                max_windows: usize::try_from((width.max(1) - 1) / schedule.step_ms + 1).ok()?,
            },
            statistics_only,
        };
        Some((scan, interval))
    }

    pub(super) fn prepare(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        root: SeriesRoot,
        mut node: NodeId,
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
        let mut maps = AccountedVec::new(account, MemoryKind::Workspace);
        let mut invariant_depth = None;
        loop {
            control.check()?;
            account.work(1);
            if invariant_depth.is_none() && prepared.flags().invariants[node.0] {
                invariant_depth = Some(maps.len());
            }
            match &arena[node].expression {
                Expr::Selector(selector) => {
                    let fixed = prepared.timestamp(node, &selector.modifiers).is_some();
                    let clock_values = query.timestamp_selectors[node.0];
                    let smoothed = selector.smooths_values(clock_values);
                    if clock_values && root.absence().is_some()
                        || smoothed && !matches!(root, SeriesRoot::Values)
                        || (!fixed
                            && prepared.header.step_ms != 0
                            && maps.iter().copied().any(Map::needs_tick_diagnostics))
                        || (!fixed && selector.modifiers.start_or_end.is_some())
                    {
                        return Ok(None);
                    }
                    let request_maps = if fixed && !prepared.flags().invariants[expression.root.0] {
                        let Some(depth) = invariant_depth else {
                            return Ok(None);
                        };
                        let outer = &maps[..depth];
                        if !matches!(root, SeriesRoot::Values)
                            || outer.iter().copied().any(Map::needs_tick_diagnostics)
                            || !matches!(
                                outer.last(),
                                Some(Map::Function(
                                    PointwiseFunction::Timestamp
                                        | PointwiseFunction::Float(
                                            crate::float_functions::FloatFunction::Calendar(_),
                                            _
                                        )
                                ))
                            )
                        {
                            return Ok(None);
                        }
                        depth
                    } else {
                        0
                    };
                    let lookup = if fixed {
                        let source = Grid::from(prepared.scope_header(node, header));
                        if source.start_ms != source.end_ms
                            || !grid.steps().is_ok_and(|steps| steps > 0)
                            || prepared.offset(node, selector.modifiers.original_offset) % 1_000_000
                                != 0
                            || !clock_values
                                && maps[request_maps..].iter().any(|map| {
                                    matches!(
                                        map,
                                        Map::Function(
                                            PointwiseFunction::Timestamp
                                                | PointwiseFunction::StartTimestamp { .. }
                                        )
                                    )
                                })
                            || !crate::evaluator::supports_selector_clock(
                                node,
                                &selector.modifiers,
                                prepared,
                                clock_values,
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
                    let offset_ms = prepared.selector_lookup_offset(
                        node,
                        &selector.modifiers,
                        lookup.start_ms,
                        lookup.start_ms,
                        clock_values,
                    ) / 1_000_000;
                    let Some(start_ms) = lookup.start_ms.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    let last =
                        lookup.end_ms - (lookup.end_ms - lookup.start_ms) % lookup.interval_ms;
                    let Some(end_ms) = last.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    if start_ms.checked_sub(lookback_ms).is_none()
                        || selector.smoothed && end_ms.checked_add(lookback_ms).is_none()
                        || smoothed
                            && prepared
                                .lookback_ns(query.options.lookback_ms)
                                .checked_mul(2)
                                .is_none()
                    {
                        return Ok(None);
                    }
                    let labels = map_labels(
                        &maps,
                        LabelProjection::All,
                        query.options.delayed_name_removal,
                    );
                    let schedule = SelectorSchedule {
                        start_ms,
                        end_ms,
                        step_ms: lookup.interval_ms,
                        lookback_ms,
                    };
                    if smoothed
                        && !fixed
                        && prepared.header.step_ms != 0
                        && Self::moving_smooth(
                            schedule,
                            grid.end_ms - grid.start_ms,
                            prepared.lookback_ns(query.options.lookback_ms),
                            selector.skip_histogram_buckets,
                        )
                        .is_none()
                    {
                        return Ok(None);
                    }
                    return Ok(Some(Self {
                        selector: node,
                        root,
                        schedule,
                        invariant_output: fixed.then_some(grid),
                        request_maps,
                        offset_ms,
                        clock_values,
                        smoothed,
                        labels,
                        statistics_only: selector.skip_histogram_buckets,
                        maps,
                    }));
                }
                _ => {
                    let Some(child) =
                        maps::map_child(query, prepared, node, &mut maps, control, account)?
                    else {
                        return Ok(None);
                    };
                    node = child;
                }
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
        let width = schedule.lookback_ms.max(1);
        let operations = OrderedLabels::prepare(
            &self.maps,
            query,
            prepared,
            LabelProjection::All,
            self.root,
            control,
            account,
        )?;
        let has_rewrites = operations.is_some();
        if !self.smoothed && !self.clock_values {
            catalog
                .query()
                .set_forward_range(schedule.start_ms, schedule.step_ms, width);
        }
        let mut notes = match catalog.expand(self.selector, control, account) {
            Ok(notes) => notes,
            Err(error) => {
                *annotations = error.annotations.finish();
                return Err(error.error.into());
            }
        };
        let result = self.run_selected(
            query, catalog, scope, control, account, sink, width, operations, &mut notes,
        );
        if (!self.smoothed && !has_rewrites)
            || result.is_ok()
            || matches!(&result, Err(ExecutionError::Sink(_)))
        {
            *annotations = notes.finish();
        }
        result
    }

    #[allow(clippy::too_many_arguments)]
    fn run_selected<Q: QueryProvider, S: OutputSink>(
        &self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        mut width: i64,
        operations: Option<OrderedLabels<'_>>,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        let schedule = self.schedule;
        let labels = if let Some(calls) = &operations {
            calls.check(catalog, self.selector, control, account)?;
            SeriesLabels::Rewritten(calls)
        } else {
            maps::check_histogram_roster(&self.maps, catalog, self.selector, control, account)?;
            SeriesLabels::Projected(self.labels)
        };
        let target = self.output_target(
            query,
            scope.prepared,
            catalog,
            operations.is_some(),
            control,
            account,
        )?;
        let _inner = account.phase(crate::statistics::Phase::Inner);
        let mut output = SelectionOutput {
            plan: self,
            labels,
            progress: PrimaryProgress::new(account, 0, self.invariant_output.is_none()),
            control,
            account,
            sink,
            effects: MapEffects::new(&self.maps[self.request_maps..], query, control, account),
            target,
        };
        let smoothed_input = self.smoothed.then(|| {
            crate::range_extended::smooth_input(
                schedule.start_ms,
                scope.prepared.lookback_ns(query.options.lookback_ms),
                Some(scope.data_bounds),
            )
        });
        let moving_smooth = smoothed_input
            .filter(|_| self.invariant_output.is_none() && scope.prepared.header.step_ms != 0)
            .map(|_| {
                let header = scope.prepared.evaluator_header();
                Self::moving_smooth(
                    schedule,
                    header.end_ms - header.start_ms,
                    scope.prepared.lookback_ns(query.options.lookback_ms),
                    self.statistics_only,
                )
                .expect("validated smoothed selector clock")
            });
        if self.clock_values {
            self.run_clocks(catalog, scope.data_bounds, &mut output)?;
            return output.finish(query, catalog, labels, notes);
        }
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            account.work(1);
            catalog
                .with_series(self.selector, ordinal, |series| {
                    if let Some(input) = smoothed_input {
                        let rewritten = std::cell::OnceCell::new();
                        let views = std::cell::OnceCell::new();
                        if matches!(output.target, SelectionTarget::Direct)
                            && matches!(labels, SeriesLabels::Projected(_))
                        {
                            labels.cached_views(series, &rewritten, &views, control, account)?;
                        }
                        let mut emit = |lookup,
                                        value: Option<SelectorValue<'_>>,
                                        kinds: &[Option<AnnotationKind>]|
                         -> Result<(), ExecutionError> {
                            if kinds.iter().any(Option::is_some) {
                                let name =
                                    maps::series_label(series, b"__name__", control, account)?
                                        .unwrap_or_default();
                                for kind in kinds.iter().copied().flatten() {
                                    notes.add(
                                        kind,
                                        name,
                                        query.expression.arena[self.selector].span,
                                        &query.expression.source,
                                        control,
                                        account,
                                    )?;
                                }
                            }
                            if let Some(value) = value {
                                // smoothSeries adds no logical memberships in the pinned evaluator.
                                output.emit(
                                    ordinal,
                                    series,
                                    || {
                                        labels.cached_views(
                                            series, &rewritten, &views, control, account,
                                        )
                                    },
                                    lookup,
                                    SelectorPoint {
                                        time_ms: lookup,
                                        start_time_ms: 0,
                                        value,
                                    },
                                    0,
                                )?;
                            }
                            Ok(())
                        };
                        if let Some((scan, interval)) = &moving_smooth {
                            let mut work = WindowWork::default();
                            let result = scan.run(
                                || {
                                    MovingWindows::new(
                                        WindowOperator::SmoothedSelector,
                                        scan.ticks.start_ms,
                                        account,
                                        true,
                                    )
                                },
                                series,
                                scope.data_bounds,
                                Some(*interval),
                                control,
                                account,
                                &mut work,
                                &mut |end, value, _, notes| {
                                    emit(
                                        end - schedule.lookback_ms,
                                        value.map(SelectorValue::Borrowed),
                                        notes,
                                    )
                                },
                            );
                            catalog.query().forward_range_work(
                                work.folds,
                                work.max_windows,
                                work.max_resets,
                            );
                            return result;
                        }
                        let result = crate::streaming::selector::smooth_once(
                            series,
                            input,
                            self.statistics_only,
                            control,
                            account,
                        )?;
                        let kinds = result.annotations;
                        return emit(
                            schedule.start_ms,
                            result.into_parts().map(SelectorValue::Owned),
                            &kinds,
                        );
                    }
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
                    if self.maps.is_empty()
                        && let SelectionTarget::Missing(missing) = &mut output.target
                    {
                        let input =
                            crate::streaming::open_cursor(series, bounds, control, account)?;
                        schedule.scan_presence(input, span, control, account, |time, units| {
                            output.progress.add(units);
                            Ok(missing.present(time + self.offset_ms, control, account)?)
                        })?;
                        return Ok(());
                    }
                    // A filter can drop every value. Rewrite only when the member publishes.
                    let rewritten = std::cell::OnceCell::new();
                    let views = std::cell::OnceCell::new();
                    if matches!(output.target, SelectionTarget::Direct)
                        && matches!(labels, SeriesLabels::Projected(_))
                    {
                        labels.cached_views(series, &rewritten, &views, control, account)?;
                    }
                    let input = crate::streaming::open_cursor(series, bounds, control, account)?;
                    scan_projected(
                        input,
                        schedule,
                        span,
                        self.statistics_only,
                        control,
                        account,
                        |time, sample, units| {
                            output.emit(
                                ordinal,
                                series,
                                || {
                                    labels
                                        .cached_views(series, &rewritten, &views, control, account)
                                },
                                time,
                                sample,
                                units,
                            )
                        },
                    )
                })
                .expect("expanded selector series")?;
            if let SelectionTarget::Missing(missing) = &mut output.target {
                missing.finish_member(control, account)?;
            }
        }
        output.finish(query, catalog, labels, notes)
    }

    fn run_clocks<Q: QueryProvider, S: OutputSink>(
        &self,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        output: &mut SelectionOutput<'_, S>,
    ) -> Result<(), ExecutionError> {
        let schedule = self.schedule;
        let (control, account) = (output.control, output.account);
        let series_labels = output.labels;
        catalog.with_roster(self.selector, |roster| {
            let fixed = self.invariant_output.is_some();
            if fixed || roster.len() > 1 {
                // Raw fixed lookups must observe the initial physical sample even outside the lookup window.
                // Multiple live clock members need independent native cursors.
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
                if !fixed && roster.len() == 1 {
                    let width = span.scan_width(schedule.lookback_ms).max(1);
                    // A gapped lookup may need the first successor in the extended storage span.
                    if bounds.end_ms > schedule.end_ms && schedule.step_ms > width {
                        catalog.query().set_forward_range(0, 0, 0);
                    } else {
                        catalog.query().set_forward_range(
                            schedule.start_ms,
                            schedule.step_ms,
                            width,
                        );
                    }
                }
                let labels = if matches!(output.target, SelectionTarget::Direct)
                    && matches!(series_labels, SeriesLabels::Projected(_))
                {
                    projected_labels(series, self.labels, control, account)?.1
                } else {
                    // Staged and rewritten output resolve labels at publication.
                    AccountedVec::new(account, MemoryKind::Workspace)
                };
                let member = open_clock_member(series, bounds, schedule, control, account)?;
                members.push((ordinal, labels, member));
            }
            if fixed {
                for (ordinal, labels, member) in members {
                    let series = &roster[ordinal].value;
                    if let Some(point) = member.fixed_point(
                        schedule.start_ms,
                        series.native_selector_span(),
                        control,
                    )? {
                        output.emit(
                            ordinal,
                            series,
                            || Ok(&labels),
                            schedule.start_ms,
                            point.into(),
                            1,
                        )?;
                    }
                }
                return Ok(());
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
                    let series = &roster[*ordinal].value;
                    member.visit(tick, control, |time_ms, point, units| {
                        // Each public callback carries the full row. Share its lifetime with this point.
                        let rewritten = std::cell::OnceCell::new();
                        let views = std::cell::OnceCell::new();
                        output.emit(
                            *ordinal,
                            series,
                            || match series_labels {
                                SeriesLabels::Projected(_) => Ok(&labels[..]),
                                SeriesLabels::Rewritten(_) => series_labels
                                    .cached_views(series, &rewritten, &views, control, account),
                            },
                            time_ms,
                            point.into(),
                            units,
                        )
                    })?;
                }
                clock.advance();
            }
            Ok(())
        })
    }

    fn output_target<Q: QueryProvider>(
        &self,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        catalog: &Catalog<'_, Q>,
        has_rewrites: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<SelectionTarget, ExecutionError> {
        let delayed = query.options.delayed_name_removal;
        let fixed = self.invariant_output.is_some();
        let absent = self.root.absence();
        let unstaged = || match absent {
            Some(argument) => SelectionTarget::Missing(MissingTicks::new(
                argument,
                Grid::from(prepared.evaluator_header()),
                fixed,
                account,
            )),
            None => SelectionTarget::Direct,
        };
        if has_rewrites {
            return Ok(
                if absent.is_none() && (fixed || prepared.header.step_ms == 0) {
                    SelectionTarget::Staged(ProductiveTick::new(None, false, delayed, account))
                } else {
                    unstaged()
                },
            );
        }
        let has_scalar = self
            .maps
            .iter()
            .any(|map| matches!(map, Map::Scalar { .. }));
        if self.maps.is_empty() && (absent.is_some() || (!fixed && !delayed && !self.smoothed)) {
            return Ok(unstaged());
        }
        let header = prepared.evaluator_header();
        // rangeEval checks the original hash before delayed cleanup on an uncollapsed clock.
        let check_raw = (!fixed || self.request_maps != 0)
            && delayed
            && !self.maps.is_empty()
            && header.start_ms != header.end_ms;
        let keys = projection_collisions(
            &self.maps,
            LabelProjection::All,
            check_raw.then_some(LabelProjection::All),
            self.labels,
            delayed,
            |labels| projected_keys_collide(catalog, self.selector, labels, control, account),
        )?;
        if keys.intermediate
            || (keys.output || keys.input)
                && (absent.is_some()
                    || fixed
                    || has_scalar
                    || self.schedule.start_ms != self.schedule.end_ms
                    || !matches!(&*self.maps, [Map::Function(_)]))
        {
            return Err(EvaluationError::Unsupported(
                "streaming selector output keys require a productive merger",
            )
            .into());
        }
        let stage_scalar = has_scalar && prepared.header.step_ms == 0;
        let stage_smooth = self.smoothed && prepared.header.step_ms == 0;
        if absent.is_some()
            || (!keys.output && !keys.input && !fixed && !stage_scalar && !stage_smooth)
        {
            return Ok(unstaged());
        }
        let before_output = if delayed {
            keys.input.then_some(LabelProjection::All)
        } else {
            keys.output.then_some(self.labels)
        };
        Ok(SelectionTarget::Staged(ProductiveTick::new(
            before_output,
            delayed && keys.output,
            delayed,
            account,
        )))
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
    fn label_preflight_releases_unchanged_label_bytes_before_sampling() {
        let control = Control::default();
        let engine = Engine::default();
        let query = engine
            .compile(
                br#"label_replace(label_join(counter_total, "row", "/", "job", "instance"), "copy", "$1", "row", "(.*)")"#,
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let members = 64;
        let widths = [1, 8192];
        let peaks = widths.map(|width| {
            let mut provider = FixtureProvider::new(0, 1, members);
            for row in &mut provider.series {
                row.labels.push((b"padding".to_vec(), vec![b'x'; width]));
            }
            let report = query.collect_streaming_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
            );
            assert!(report.result.unwrap().series.is_empty());
            provider.assert_closed();
            report.observations.memory[MemoryKind::Workspace as usize].peak
        });
        // Keeping every member's unchanged field would add at least this entire payload.
        let roster_growth = members * (widths[1] - widths[0]);
        assert!(
            peaks[1].saturating_sub(peaks[0]) < roster_growth as u64 / 2,
            "{peaks:?}"
        );
    }

    #[test]
    fn label_calls_preserve_selector_values_and_rewrite_each_fixed_or_moving_member() {
        let engine = Engine::default();
        let control = Control::default();
        for (selector, values) in [
            ("counter_total", [3.0_f64, 4.0, 5.0]),
            ("counter_total @ 2", [2.0_f64; 3]),
        ] {
            let expression = format!(
                r#"label_replace(label_join({selector}, "row", "/", "job", "instance"), "__name__", "$1", "row", "(.*)")"#
            );
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(8, 1, 2);
            let report = query.collect_streaming_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            let answer = report.result.unwrap();
            assert_eq!(answer.series.len(), 2);
            for (ordinal, row) in answer.series.iter().enumerate() {
                let key = format!("worker/{ordinal}");
                for name in [b"__name__".as_slice(), b"row"] {
                    let label = row
                        .labels
                        .0
                        .iter()
                        .find(|label| &label.name[..] == name)
                        .unwrap();
                    assert_eq!(&label.value[..], key.as_bytes());
                }
                assert_eq!(row.points.len(), values.len());
                for (i, (point, expected)) in row.points.iter().zip(values).enumerate() {
                    assert_eq!(point.time_ms, 3000 + i as i64 * 1000);
                    assert!(
                        matches!(point.value, crate::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                    );
                }
            }
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                2
            );
            provider.assert_closed();
            drop((answer, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    #[test]
    fn a_fixed_literal_map_preserves_filter_values_and_repeats_one_physical_result() {
        let engine = Engine::default();
        let control = Control::default();
        let request = QueryRequest::Range {
            start_ms: 7000,
            end_ms: 10000,
            step_ms: 1000,
        };
        for (expr, expected, keep_name) in [
            ("3 < counter_total @ 4", 4.0_f64, true),
            ("counter_total @ 4 < bool 3", 0.0, false),
            ("(-2) * last_over_time(counter_total[3s] @ 4)", -8.0, false),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(8, 1, 2);
            let output = query
                .collect_streaming_reported(&provider, request, &control)
                .result
                .unwrap();
            assert_eq!(output.series.len(), 2);
            for series in &output.series {
                assert_eq!(
                    series
                        .labels
                        .0
                        .iter()
                        .any(|label| &label.name[..] == b"__name__"),
                    keep_name
                );
                assert_eq!(series.points.len(), 4);
                for (i, p) in series.points.iter().enumerate() {
                    assert_eq!(p.time_ms, 7000 + i as i64 * 1000);
                    assert!(
                        matches!(p.value, crate::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                    );
                }
            }
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                2
            );
            provider.assert_closed();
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
    fn a_fixed_direct_clock_uses_the_raw_lookup_and_counts_one_read() {
        let control = Control::default();
        for (expression, expected) in [
            ("timestamp(counter_total @ 4 offset -1s)", 4.0_f64),
            ("abs(start_timestamp(counter_total @ 4 offset -1s))", 1.5),
        ] {
            let query = Engine::default()
                .compile(
                    expression.as_bytes(),
                    EngineOptions {
                        parser: ParserOptions {
                            experimental_functions: true,
                            ..ParserOptions::default()
                        },
                        lookback_ms: 2000,
                        start_timestamps: true,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(8, 2, 1);
            provider.series[0].source.sample = |index| Sample {
                start_time_ms: 1500,
                ..counter(index)
            };
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 8200,
                    end_ms: 11350,
                    step_ms: 1000,
                },
                &control,
                &mut sink,
            );
            report.result.unwrap();
            assert!(sink.committed);
            assert_eq!(
                sink.points,
                [8200, 9200, 10200, 11200].map(|t| (t, expected.to_bits()))
            );
            let samples = report.observations.statistics.samples;
            assert_eq!(
                (samples.samples_read, samples.total_queryable_samples),
                (1, 4)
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
    fn request_clock_maps_evaluate_after_the_fixed_child() {
        let control = Control::default();
        let ticks = [59_000, 90_000, 121_000];
        for (expression, histogram, expected) in [
            (
                "minute(timestamp(abs(counter_total @ 8)))",
                false,
                Some([0.0, 1.0, 2.0]),
            ),
            ("timestamp(abs(counter_total @ 8))", true, None),
            ("minute(counter_total @ 8)", true, None),
            (
                "timestamp(timestamp(counter_total @ 8))",
                true,
                Some([59.0, 90.0, 121.0]),
            ),
        ] {
            let query = Engine::default()
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(10, 4, 1);
            if histogram {
                provider.series[0].source.sample = |i| Sample {
                    value: crate::value::SampleValue::FloatHistogram(Default::default()),
                    ..counter(i)
                };
            }
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: ticks[0],
                    end_ms: ticks[2],
                    step_ms: 31_000,
                },
                &control,
                &mut sink,
            );
            report.result.unwrap();
            assert!(sink.committed);
            let want: Vec<_> = expected
                .into_iter()
                .flat_map(|row: [f64; 3]| ticks.into_iter().zip(row.map(f64::to_bits)))
                .collect();
            assert_eq!(sink.points, want, "{expression}");
            let samples = report.observations.statistics.samples;
            assert!(samples.samples_read > 0);
            assert_eq!(samples.total_queryable_samples, samples.samples_read * 3);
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
    fn fixed_clock_faults_follow_the_lookup_and_the_original_storage_bounds() {
        let control = Control::default();
        for (reference, fail_page, succeeds) in [
            ("3", 1, true),
            ("4 offset 1s", 1, false),
            ("4 offset -8s", 0, false),
        ] {
            let query = Engine::default()
                .compile(
                    format!("timestamp(counter_total @ {reference})").as_bytes(),
                    EngineOptions {
                        lookback_ms: 3000,
                        ..EngineOptions::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(16, 16, 1);
            provider.series[0].source.fail_page = Some(fail_page);
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(
                &provider,
                QueryRequest::Instant { time_ms: 15_000 },
                &control,
                &mut sink,
            );
            if succeeds {
                report.result.unwrap();
                assert_eq!(sink.points, [(15_000, 3.0_f64.to_bits())]);
                report.observations.assert_memory_released();
            } else {
                assert!(matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(_)
                    )))
                ));
                assert!(sink.aborted && sink.points.is_empty());
                report.assert_retained_callback_error_memory();
            }
            provider.assert_closed();
        }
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
    fn a_nested_map_defers_an_intermediate_collision_before_opening_either_series() {
        let control = Control::default();
        let engine = Engine::default();
        let expression = b"abs(histogram_count({__name__=~\"a|b\"}))";
        let request = QueryRequest::Instant { time_ms: 1000 };

        // These different sets hash alike after dropping the name. Dropping the unit separates them.
        let units: [&[u8]; 2] = [
            b"Aaaaa\0\0\0\0\0\0\0\0pad!",
            b"Bbbbb\x1d\x3d\x12\x15\x19\x40\x4c\x18\xf5ad!",
        ];
        for delayed in [false, true] {
            let query = engine
                .compile(
                    expression,
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(1, 1, 2);
            for (i, row) in provider.series.iter_mut().enumerate() {
                let name = [b"a", b"b"][i];
                row.labels = vec![
                    (b"__name__".to_vec(), name.to_vec()),
                    (b"__unit__".to_vec(), units[i].to_vec()),
                    (b"z".to_vec(), name.to_vec()),
                ];
                row.source.sample = |index| Sample {
                    value: crate::value::SampleValue::FloatHistogram(
                        crate::histogram::FloatHistogram {
                            schema: 0,
                            count: 2.0,
                            sum: 3.0,
                            ..Default::default()
                        },
                    ),
                    ..counter(index)
                };
            }
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
            if delayed {
                assert!(report.result.is_ok());
                assert_eq!(sink.points, [(1000, 2.0_f64.to_bits()); 2]);
            } else {
                assert!(matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Unsupported(_)))
                ));
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    0
                );
                assert!(sink.points.is_empty());
            }
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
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
