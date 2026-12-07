// SPDX-License-Identifier: GPL-3.0-or-later
//! Tick-major resumable selector members.
use super::*;
use crate::{
    instant_select::{ProjectedSeed, Projector},
    statistics::ValueParts,
    streaming::{SeriesSource, Vector},
};

trait SelectionValue {
    fn sample(&self) -> SampleValueRef<'_>;
}
impl SelectionValue for ValueParts {
    fn sample(&self) -> SampleValueRef<'_> {
        self.as_ref()
    }
}
impl SelectionValue for crate::instant_statistics::OwnedProjection {
    fn sample(&self) -> SampleValueRef<'_> {
        self.as_ref()
    }
}

struct SelectorMember<'a, S: SeriesSource, P: Projector> {
    ordinal: usize,
    reader: crate::streaming::SeriesReader<S>,
    span: crate::storage::SelectorSpan,
    through: Option<i64>,
    seed: Option<ProjectedSeed<P::Value>>,
    projector: P,
    views: Option<AccountedVec<crate::storage::LabelRef<'a>>>,
}

impl SelectionPlan {
    #[allow(clippy::too_many_arguments)]
    fn run_projected_members<P, Q, O>(
        &self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        output: &mut SelectionOutput<'_, O>,
        width: &mut i64,
    ) -> Result<(), ExecutionError>
    where
        P: Projector<Error = ExecutionError> + Default,
        P::Value: SelectionValue,
        Q: QueryProvider,
        O: OutputSink,
    {
        let schedule = self.schedule;
        let labels = output.labels;
        let (control, account) = (output.control, output.account);
        catalog.with_roster(self.selector, |roster| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::new_in(Some(&workspace));
            for (ordinal, row) in roster.iter().enumerate() {
                control.check()?;
                account.work(1);
                let series = &row.value;
                let span = series.native_selector_span();
                let bounds = span.read_bounds(data_bounds, schedule.lookback_ms);
                if bounds.start_ms > bounds.end_ms.min(schedule.end_ms) {
                    continue;
                }
                let scan_width = span.scan_width(schedule.lookback_ms).max(1);
                if scan_width != *width {
                    catalog.query().set_forward_range(
                        schedule.start_ms,
                        schedule.step_ms,
                        scan_width,
                    );
                    *width = scan_width;
                }
                let views = if matches!(output.target, SelectionTarget::Direct)
                    && let SeriesLabels::Projected(projection) = labels
                {
                    Some(projected_labels(series, projection, control, account)?.1)
                } else {
                    None
                };
                let reader = crate::streaming::open_cursor(series, bounds, control, account)?;
                members.push(SelectorMember {
                    ordinal,
                    reader,
                    span,
                    through: None,
                    seed: None,
                    projector: P::default(),
                    views,
                });
            }
            let mut tick = schedule.start_ms;
            let mut row = crate::streaming::Row::new(control, account);
            loop {
                row.begin()?;
                row.work(1);
                let tick_result: Result<(), ExecutionError> = (|| {
                    for member in &mut *members {
                        let series = &roster[member.ordinal].value;
                        let seed = member
                            .seed
                            .take()
                            .map(|seed| (member.through.expect("seeded selector tick"), seed));
                        let window = crate::instant_select::InstantWindow::for_selector(
                            tick,
                            tick,
                            schedule.step_ms,
                            schedule.lookback_ms,
                            member.span,
                            TimeBounds {
                                start_ms: member.reader.bounds().start_ms,
                                end_ms: tick,
                            },
                            false,
                        );
                        let state = crate::streaming::visit_once_row(
                            &mut member.reader,
                            window,
                            &mut row,
                            &mut member.projector,
                            seed,
                        )?;
                        if let Some(point) = state.selected() {
                            let (time_ms, start_time_ms, value) = point.parts();
                            let units = point.units();
                            let rewritten = std::cell::OnceCell::new();
                            let cached = std::cell::OnceCell::new();
                            output.emit(
                                member.ordinal,
                                series,
                                || {
                                    if let Some(views) = &member.views {
                                        Ok(views)
                                    } else {
                                        labels.cached_views(
                                            series, &rewritten, &cached, control, account,
                                        )
                                    }
                                },
                                tick,
                                SelectorPoint {
                                    time_ms,
                                    start_time_ms,
                                    value: SelectorValue::Borrowed(value.sample()),
                                },
                                units,
                            )?;
                        }
                        member.seed = Some(state);
                        member.through = Some(tick);
                    }
                    if self.invariant_output.is_none()
                        && let SelectionTarget::Missing(absence) = &mut output.target
                    {
                        absence.publish_tick(
                            tick + self.offset_ms,
                            query,
                            false,
                            output.sink,
                            control,
                            account,
                        )?;
                    }
                    Ok(())
                })();
                for member in &mut *members {
                    member.reader.sync_resources();
                }
                row.end();
                tick_result?;
                let Some(next) = tick
                    .checked_add(schedule.step_ms)
                    .filter(|next| *next <= schedule.end_ms)
                else {
                    break;
                };
                tick = next;
            }
            Ok(())
        })
    }

    pub(super) fn run_smooth_members<Q: QueryProvider, O: OutputSink>(
        &self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        scan: MovingScan,
        interval: crate::streaming::MatrixInterval,
        output: &mut SelectionOutput<'_, O>,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        struct SmoothMember<'a, S: SeriesSource> {
            ordinal: usize,
            reader: crate::streaming::SeriesReader<S>,
            decoder: Option<crate::histogram_stats::StatisticsDecoder>,
            views: Option<AccountedVec<crate::storage::LabelRef<'a>>>,
        }
        let labels = output.labels;
        let (control, account) = (output.control, output.account);
        catalog.with_roster(self.selector, |roster| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::new_in(Some(&workspace));
            for (ordinal, row) in roster.iter().enumerate() {
                control.check()?;
                let series = &row.value;
                let views = if matches!(output.target, SelectionTarget::Direct)
                    && let SeriesLabels::Projected(projection) = labels
                {
                    Some(projected_labels(series, projection, control, account)?.1)
                } else {
                    None
                };
                let Some(reader) = crate::streaming::open_window_cursor(
                    series,
                    data_bounds,
                    Some(interval),
                    control,
                    account,
                )?
                else {
                    continue;
                };
                members.push(SmoothMember {
                    ordinal,
                    reader,
                    decoder: scan
                        .statistics_only
                        .then(crate::histogram_stats::StatisticsDecoder::default),
                    views,
                });
            }
            let mut work = WindowWork::default();
            let result = (|| {
                let mut tick = scan.ticks.start_ms;
                let mut row = crate::streaming::Row::new(control, account);
                loop {
                    row.begin()?;
                    let next = tick
                        .checked_add(scan.schedule.step_ms)
                        .filter(|next| *next <= scan.ticks.end_ms);
                    let tick_result: Result<(), ExecutionError> = (|| {
                        for member in &mut *members {
                            let series = &roster[member.ordinal].value;
                            scan.advance_tick(
                                &mut member.reader,
                                tick,
                                data_bounds,
                                &mut member.decoder,
                                &mut row,
                            )?;
                            let released = next.and_then(|next| {
                                member
                                    .reader
                                    .scanned_to()
                                    .map(|scanned| (next - scan.schedule.width).min(scanned))
                            });
                            let (result, _, release_from) = scan.evaluate_tick(
                                WindowOperator::SmoothedSelector,
                                &mut member.reader,
                                tick,
                                released,
                                &mut row,
                                control,
                                account,
                                &mut work,
                            )?;
                            if next.is_none() {
                                member.reader.close(&mut row)?;
                            }
                            let lookup = tick - self.schedule.lookback_ms;
                            if result.annotations.iter().any(Option::is_some) {
                                let name =
                                    maps::series_label(series, b"__name__", control, account)?
                                        .unwrap_or_default();
                                for kind in result.annotations.iter().copied().flatten() {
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
                            if let Some(value) = &result.value {
                                let rewritten = std::cell::OnceCell::new();
                                let cached = std::cell::OnceCell::new();
                                output.emit(
                                    member.ordinal,
                                    series,
                                    || {
                                        if let Some(views) = &member.views {
                                            Ok(views)
                                        } else {
                                            labels.cached_views(
                                                series, &rewritten, &cached, control, account,
                                            )
                                        }
                                    },
                                    lookup,
                                    SelectorPoint {
                                        time_ms: lookup,
                                        start_time_ms: 0,
                                        value: SelectorValue::Borrowed(value.as_ref()),
                                    },
                                    0,
                                )?;
                            }
                            if let Some(released) = released
                                && member
                                    .reader
                                    .keep_from()
                                    .is_some_and(|first| first <= released)
                            {
                                member.reader.release(
                                    release_from.unwrap_or(released.saturating_add(1)),
                                    &mut row,
                                )?;
                            }
                        }
                        if let SelectionTarget::Missing(absence) = &mut output.target {
                            absence.publish_tick(
                                tick - self.schedule.lookback_ms + self.offset_ms,
                                query,
                                false,
                                output.sink,
                                control,
                                account,
                            )?;
                        }
                        Ok(())
                    })();
                    for member in &mut *members {
                        member.reader.sync_resources();
                    }
                    row.end();
                    tick_result?;
                    let Some(next) = next.filter(|next| *next <= scan.ticks.end_ms) else {
                        break;
                    };
                    tick = next;
                }
                Ok::<(), ExecutionError>(())
            })();
            catalog
                .query()
                .forward_range_work(work.folds, work.max_windows, work.max_resets);
            result
        })
    }

    pub(super) fn run_full_members<Q: QueryProvider, O: OutputSink>(
        &self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        output: &mut SelectionOutput<'_, O>,
        width: &mut i64,
    ) -> Result<(), ExecutionError> {
        self.run_projected_members::<crate::streaming::selector::FullValue, Q, O>(
            query,
            catalog,
            data_bounds,
            output,
            width,
        )
    }

    pub(super) fn run_statistics_members<Q: QueryProvider, O: OutputSink>(
        &self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        output: &mut SelectionOutput<'_, O>,
        width: &mut i64,
    ) -> Result<(), ExecutionError> {
        self.run_projected_members::<
            crate::instant_statistics::ScheduledProjection<ExecutionError>,
            Q,
            O,
        >(query, catalog, data_bounds, output, width)
    }
}
