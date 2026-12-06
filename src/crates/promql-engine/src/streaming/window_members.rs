// SPDX-License-Identifier: GPL-3.0-or-later
//! Tick-major roster execution for one stored range operator.
use super::*;
use crate::{
    result::OwnedValue,
    streaming::{Row, SeriesReader, SeriesSource, Vector},
};

struct WindowMember<'a, S: SeriesSource> {
    ordinal: usize,
    name: &'a [u8],
    first_label: Option<&'a [u8]>,
    rewritten: std::cell::OnceCell<crate::result::OwnedLabels>,
    views: Option<AccountedVec<crate::storage::LabelRef<'a>>>,
    reader: SeriesReader<S>,
    decoder: Option<crate::histogram_stats::StatisticsDecoder>,
}

impl Plan {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn run_window_members<Q: QueryProvider, O: OutputSink>(
        &self,
        operator: WindowOperator,
        catalog: &Catalog<'_, Q>,
        bounds: TimeBounds,
        initial_matrix: Option<crate::streaming::MatrixInterval>,
        future_ms: i64,
        series_labels: SeriesLabels<'_>,
        missing: &mut Option<Absence>,
        run: &mut FoldRun<'_>,
        sink: &mut O,
    ) -> Result<(), ExecutionError> {
        let (control, account) = (run.control, run.account);
        catalog.with_roster(self.selector, |roster| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::new_in(Some(&workspace));
            if bounds.start_ms <= bounds.end_ms.min(self.last) {
                for (ordinal, row) in roster.iter().enumerate() {
                    control.check()?;
                    let series = &row.value;
                    let (name, views) = match series_labels {
                        SeriesLabels::Projected(projection) if missing.is_none() => {
                            let (name, labels) =
                                projected_labels(series, projection, control, account)?;
                            (name, Some(labels))
                        }
                        _ => (
                            maps::series_label(series, b"__name__", control, account)?
                                .unwrap_or_default(),
                            None,
                        ),
                    };
                    let first_label = (series.label_count() != 0).then(|| series.label(0).name);
                    let Some(reader) = crate::streaming::open_window_cursor(
                        series,
                        bounds,
                        initial_matrix,
                        control,
                        account,
                    )?
                    else {
                        continue;
                    };
                    members.push(WindowMember {
                        ordinal,
                        name,
                        first_label,
                        rewritten: std::cell::OnceCell::new(),
                        views,
                        reader,
                        decoder: self
                            .statistics_only
                            .then(crate::histogram_stats::StatisticsDecoder::default),
                    });
                }
            }
            let scan = self.series_scan();
            let result = (|| {
                let mut tick = self.first;
                let mut vector_row = Row::new(control, account);
                loop {
                    vector_row.begin()?;
                    let tick_result: Result<(), ExecutionError> = (|| {
                        for member in &mut *members {
                            let series = &roster[member.ordinal].value;
                            scan.advance_tick(
                                &mut member.reader,
                                tick,
                                bounds,
                                &mut member.decoder,
                                &mut vector_row,
                            )?;
                            let (result, units) = scan.evaluate_tick(
                                operator,
                                &mut member.reader,
                                tick,
                                &mut vector_row,
                                control,
                                account,
                                &mut run.work,
                            )?;
                            let time = tick - future_ms;
                            if matches!(self.root, SeriesRoot::AbsentOverTime(_)) {
                                run.progress.add(units);
                                run.scope
                                    .prepared
                                    .sample_statistics_time(self.fold, tick, control, account)?;
                                if result.value.is_some()
                                    && let Some(absence) = missing.as_mut()
                                {
                                    absence.present(time, control, account)?;
                                }
                            } else {
                                run.window_notes(&result.annotations, member.name)?;
                                let produced = run.value(
                                    member.ordinal,
                                    time,
                                    result.value.as_ref().map(OwnedValue::as_ref),
                                    units,
                                    member.name,
                                    member.first_label,
                                    |vector| {
                                        series_labels.metric_at(series, vector, control, account)
                                    },
                                )?;
                                if let Some(value) = produced {
                                    if let Some(absence) = missing.as_mut() {
                                        absence.present(time, control, account)?;
                                    } else {
                                        let _sample =
                                            crate::statistics::hold_float(account, value.as_ref());
                                        let owned_views;
                                        let labels = if let Some(views) = &member.views {
                                            views
                                        } else {
                                            owned_views = series_labels.views(
                                                series,
                                                &member.rewritten,
                                                control,
                                                account,
                                            )?;
                                            &owned_views
                                        };
                                        scheduled_output::emit_point(
                                            sink,
                                            member.ordinal,
                                            labels,
                                            SampleRef {
                                                time_ms: time,
                                                start_time_ms: 0,
                                                value: value.as_ref(),
                                            },
                                            control,
                                            account,
                                        )?;
                                        account.output(1);
                                    }
                                }
                            }
                            if let (Some(next), Some(scanned)) = (
                                tick.checked_add(self.schedule.step_ms),
                                member.reader.scanned_to(),
                            ) {
                                let released = (next - self.schedule.width).min(scanned);
                                if member
                                    .reader
                                    .keep_from()
                                    .is_some_and(|first| first <= released)
                                {
                                    let from = if matches!(
                                        operator,
                                        WindowOperator::Transitions { anchored: true, .. }
                                    ) {
                                        released
                                    } else {
                                        released.saturating_add(1)
                                    };
                                    member.reader.release(from, &mut vector_row)?;
                                }
                            }
                        }
                        if let Some(absence) = missing.as_mut() {
                            absence.publish_tick(
                                tick - future_ms,
                                run.compiled,
                                matches!(self.root, SeriesRoot::AbsentOverTime(_))
                                    && run.compiled.options.delayed_name_removal,
                                sink,
                                control,
                                account,
                            )?;
                        }
                        Ok(())
                    })();
                    for member in &mut *members {
                        member.reader.sync_resources();
                    }
                    vector_row.end();
                    tick_result?;
                    let Some(next) = tick
                        .checked_add(self.schedule.step_ms)
                        .filter(|next| *next <= self.last)
                    else {
                        break;
                    };
                    tick = next;
                }
                Ok::<(), ExecutionError>(())
            })();
            result
        })
    }
}
