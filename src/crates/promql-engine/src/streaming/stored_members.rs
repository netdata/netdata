// SPDX-License-Identifier: GPL-3.0-or-later
//! Tick-major publication of a fixed stored matrix over changing request parameters.
use super::*;
use crate::query_scopes::Traversal;

struct StoredMember<S: SeriesSource> {
    ordinal: usize,
    id: Option<usize>,
    reader: MatrixStream<S>,
    rewritten: std::cell::OnceCell<crate::result::OwnedLabels>,
}

impl FoldRun<'_> {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn run_changing_stored<Q: QueryProvider, O: OutputSink>(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        catalog: &Catalog<'_, Q>,
        labels: SeriesLabels<'_>,
        range_operands: &mut RangeOperands,
        missing: &mut Option<Absence>,
        sink: &mut O,
    ) -> Result<(), ExecutionError> {
        let (control, account) = (self.control, self.account);
        catalog.with_roster(self.plan.selector, |roster| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::new_in(Some(&workspace));
            for (ordinal, row) in roster.iter().enumerate() {
                control.check()?;
                let reader = open_matrix(
                    &row.value,
                    self.scope.data_bounds,
                    window.matrix,
                    control,
                    account,
                )?;
                if let Some(reader) = reader {
                    members.push(StoredMember {
                        ordinal,
                        id: (!self.compiled.options.delayed_name_removal).then_some(ordinal),
                        reader,
                        rewritten: std::cell::OnceCell::new(),
                    });
                }
            }
            let mut clock = Traversal::new(window.output, true);
            let mut time = window.value_time_ms;
            let mut first = true;
            let mut productive = 0;
            let mut source_row = crate::streaming::Row::new(control, account);
            loop {
                source_row.begin()?;
                let final_tick =
                    time.wrapping_add(window.output.interval_ms) > window.output.end_ms;
                let tick_result: Result<(), ExecutionError> = (|| {
                    let mut at = window;
                    at.value_time_ms = time;
                    at = at_time(at, range_operands, control, account)?;
                    for member in &mut *members {
                        let series = &roster[member.ordinal].value;
                        let (result, units) = self.reduce_stored(
                            at,
                            physical,
                            catalog.query(),
                            &mut member.reader,
                            if first { Read::Forward } else { Read::Replay },
                            &mut source_row,
                        )?;
                        if final_tick {
                            member.reader.close(&mut source_row)?;
                        }
                        let Some(value) = self.stored_output(at, series, result, units)? else {
                            continue;
                        };
                        let point = SelectorPoint {
                            time_ms: time,
                            start_time_ms: 0,
                            value: SelectorValue::Owned(value),
                        };
                        let Some(value) =
                            self.map_effects
                                .apply(point, time, member.ordinal, |vector| {
                                    labels.metric_at(series, vector, control, account)
                                })?
                        else {
                            continue;
                        };
                        if let Some(absence) = missing.as_mut() {
                            absence.present(time, control, account)?;
                            continue;
                        }
                        let id = match member.id {
                            Some(id) => id,
                            None => {
                                let id = productive;
                                productive += 1;
                                member.id = Some(id);
                                id
                            }
                        };
                        let views = match labels {
                            SeriesLabels::Projected(projection) => {
                                projected_labels(series, projection, control, account)?.1
                            }
                            SeriesLabels::Rewritten(_) => {
                                labels.views(series, &member.rewritten, control, account)?
                            }
                        };
                        let _sample = crate::statistics::hold_float(account, value.as_ref());
                        scheduled_output::emit_point(
                            sink,
                            id,
                            &views,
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
                    if let Some(absence) = missing.as_mut() {
                        absence.publish_tick(
                            time,
                            self.compiled,
                            matches!(self.plan.root, SeriesRoot::AbsentOverTime(_))
                                && self.compiled.options.delayed_name_removal,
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
                source_row.end();
                tick_result?;
                first = false;
                clock.advance();
                let Some((next, _)) = clock.current() else {
                    break;
                };
                time = next;
            }
            Ok(())
        })
    }
}
