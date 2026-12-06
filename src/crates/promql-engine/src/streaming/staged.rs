// SPDX-License-Identifier: GPL-3.0-or-later
//! Publish a completed vector on its output clock.
use super::*;
use crate::{query_scopes::Traversal, result::OwnedValue};

/// Presence for the current tick; no time-indexed missing-set is retained.
pub(super) struct Absence {
    argument: NodeId,
    grid: Grid,
    fixed: bool,
    present: bool,
}

impl Absence {
    pub(super) fn new(
        argument: NodeId,
        grid: Grid,
        fixed: bool,
        _account: &QueryAccounting,
    ) -> Self {
        Self {
            argument,
            grid,
            fixed,
            present: false,
        }
    }

    pub(super) fn present(
        &mut self,
        _time: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        control.check()?;
        account.work(1);
        self.present = true;
        Ok(())
    }

    fn labels(
        &self,
        compiled: &CompiledQuery,
        drop_reserved: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<crate::result::OwnedLabels, ExecutionError> {
        let mut labels =
            crate::absence::labels(&compiled.expression, self.argument, account, control)?;
        if drop_reserved {
            labels.retain_labels_checked(account, control, |label| {
                Ok::<_, Interrupted>(!crate::evaluator::metadata(&label.name))
            })?;
        }
        Ok(labels)
    }

    pub(super) fn publish_tick(
        &mut self,
        time: i64,
        compiled: &CompiledQuery,
        drop_reserved: bool,
        sink: &mut impl OutputSink,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if self.present {
            self.present = false;
            return Ok(());
        }
        let labels = self.labels(compiled, drop_reserved, control, account)?;
        let labels = labels.views_checked(account, control)?;
        let _one = OwnedSamples::new(account, 1);
        scheduled_output::emit_point(
            sink,
            0,
            &labels,
            SampleRef {
                time_ms: time,
                start_time_ms: 0,
                value: SampleValueRef::Float(1.0),
            },
            control,
            account,
        )?;
        account.output(1);
        Ok(())
    }

    pub(super) fn publish(
        self,
        compiled: &CompiledQuery,
        drop_reserved: bool,
        sink: &mut impl OutputSink,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if !self.fixed || self.present {
            return Ok(());
        }
        let labels = self.labels(compiled, drop_reserved, control, account)?;
        let labels = labels.views_checked(account, control)?;
        let _one = OwnedSamples::new(account, 1);
        let mut time = self.grid.start_ms;
        loop {
            control.check()?;
            scheduled_output::emit_point(
                sink,
                0,
                &labels,
                SampleRef {
                    time_ms: time,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(1.0),
                },
                control,
                account,
            )?;
            account.output(1);
            let Some(next) = time
                .checked_add(self.grid.interval_ms)
                .filter(|next| *next <= self.grid.end_ms)
            else {
                break;
            };
            time = next;
        }
        Ok(())
    }
}

pub(super) struct ProductiveTick {
    before_output: Option<LabelProjection>,
    during_output: bool,
    delayed: bool,
    values: AccountedVec<(usize, OwnedValue)>,
    floats: OwnedSamples,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn absence_state_is_independent_of_the_output_grid() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let grid = Grid {
            start_ms: 0,
            end_ms: 1_000_000_000,
            interval_ms: 10,
        };
        let mut absence = Absence::new(NodeId(0), grid, false, &account);
        absence.present(0, &control, &account).unwrap();
        assert!(absence.present);
        absence.present = false;
        assert_eq!(
            account.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop(absence);
        account.snapshot().assert_memory_released();
    }
}

impl ProductiveTick {
    pub(super) fn new(
        before_output: Option<LabelProjection>,
        during_output: bool,
        delayed: bool,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            before_output,
            during_output,
            delayed,
            values: AccountedVec::new(account, MemoryKind::Workspace),
            floats: OwnedSamples::new(account, 0),
        }
    }

    pub(super) fn stage(
        &mut self,
        ordinal: usize,
        value: SelectorValue<'_>,
        request_maps: &[Map],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let dynamic = request_maps.iter().copied().any(Map::dynamic);
        let value = match request_maps.last() {
            // Literal request timestamps need only the presence of the completed child.
            Some(Map::Function(PointwiseFunction::Timestamp)) if !dynamic => OwnedValue::Float(0.0),
            Some(_) if !dynamic => match value.as_ref() {
                SampleValueRef::Float(number) => OwnedValue::Float(number),
                _ => return Ok(()), // Literal calendar functions ignore histograms.
            },
            Some(_) => value.into_owned(control, account)?,
            None => value.into_owned(control, account)?,
        };
        if matches!(value, OwnedValue::Float(_)) {
            self.floats.add(1);
        }
        self.values.push((ordinal, value));
        Ok(())
    }

    pub(super) fn check_before<Q: QueryProvider>(
        &self,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if let Some(projection) = self.before_output {
            let mut seen = crate::evaluator::UniqueKinds::new(account);
            for &(ordinal, _) in &self.values {
                control.check()?;
                let key = catalog
                    .with_series(selector, ordinal, |series| {
                        projected_hash(series, projection, control, account)
                    })
                    .expect("expanded selector series")?;
                seen.insert((key, 1), account, control)?;
            }
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn publish<Q: QueryProvider, S: OutputSink>(
        self,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        series_labels: SeriesLabels<'_>,
        grid: Grid,
        prepared: &Prepared<'_>,
        sink: &mut S,
        control: &Control,
        account: &QueryAccounting,
        maps: &[Map],
        query: &CompiledQuery,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        if maps.is_empty() {
            return self.publish_with(
                catalog,
                selector,
                series_labels,
                grid,
                sink,
                control,
                account,
                |_, _, point| Ok(Some(SelectorValue::Borrowed(point.value))),
            );
        }
        let mut effects = MapEffects::new_request(maps, query, prepared, grid, control, account)?;
        self.publish_with(
            catalog,
            selector,
            series_labels,
            grid,
            sink,
            control,
            account,
            |ordinal, series, point| {
                effects.apply(point.into(), point.time_ms, ordinal, |vector| {
                    series_labels.metric_at(series, vector, control, account)
                })
            },
        )?;
        effects.finish(notes)
    }

    #[allow(clippy::too_many_arguments)]
    fn publish_with<'q, Q: QueryProvider, S: OutputSink>(
        mut self,
        catalog: &Catalog<'q, Q>,
        selector: NodeId,
        series_labels: SeriesLabels<'_>,
        grid: Grid,
        sink: &mut S,
        control: &Control,
        account: &QueryAccounting,
        mut project: impl for<'a> FnMut(
            usize,
            &crate::query_catalog::SelectedSeries<'q, Q>,
            SampleRef<'a>,
        ) -> Result<Option<SelectorValue<'a>>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let mut cleaned = self
            .during_output
            .then(|| crate::evaluator::UniqueKinds::new(account));
        for (position, (ordinal, value)) in self.values.into_iter().enumerate() {
            control.check()?;
            catalog
                .with_series(selector, ordinal, |series| {
                    let rewritten = std::cell::OnceCell::new();
                    let labels = series_labels.views(series, &rewritten, control, account)?;
                    if let Some(seen) = &mut cleaned {
                        let key = crate::label_hash::full_views(
                            labels.iter().copied(),
                            control,
                            account,
                        )?;
                        seen.insert((key, 1), account, control)?;
                    }
                    let id = if self.delayed { position } else { ordinal };
                    let mut clock = Traversal::new(grid, true);
                    while let Some((time_ms, _)) = clock.current() {
                        control.check()?;
                        let point = SampleRef {
                            time_ms,
                            start_time_ms: 0,
                            value: value.as_ref(),
                        };
                        if let Some(value) = project(ordinal, series, point)? {
                            scheduled_output::emit_point(
                                sink,
                                id,
                                &labels,
                                SampleRef {
                                    value: value.as_ref(),
                                    ..point
                                },
                                control,
                                account,
                            )?;
                            account.output(1);
                        }
                        clock.advance();
                    }
                    Ok::<(), ExecutionError>(())
                })
                .expect("expanded selector series")?;
            if matches!(value, OwnedValue::Float(_)) {
                self.floats.resize(self.floats.units() - 1);
            }
        }
        Ok(())
    }
}
