// SPDX-License-Identifier: GPL-3.0-or-later
//! Publish a completed vector on its output clock.
use super::*;
use crate::{query_scopes::Traversal, result::OwnedValue};

/// Ticks still missing from every series examined. Each member visits its ticks in order.
pub(super) struct MissingTicks {
    grid: Grid,
    argument: NodeId,
    fixed: bool,
    remaining: AccountedVec<(i64, i64)>,
    kept: AccountedVec<(i64, i64)>,
    front: usize,
}

impl MissingTicks {
    pub(super) fn new(
        argument: NodeId,
        grid: Grid,
        fixed: bool,
        account: &QueryAccounting,
    ) -> Self {
        let mut remaining = AccountedVec::new(account, MemoryKind::Workspace);
        if grid.start_ms <= grid.end_ms {
            let last = if fixed {
                0
            } else {
                (grid.end_ms - grid.start_ms) / grid.interval_ms
            };
            remaining.push((0, last));
        }
        Self {
            grid,
            argument,
            fixed,
            remaining,
            kept: AccountedVec::new(account, MemoryKind::Workspace),
            front: 0,
        }
    }

    pub(super) fn present(
        &mut self,
        time: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let tick = if self.fixed {
            0
        } else {
            (time - self.grid.start_ms) / self.grid.interval_ms
        };
        while let Some(&(first, last)) = self.remaining.get(self.front) {
            control.check()?;
            account.work(1);
            if tick < first {
                break;
            }
            if tick > last {
                self.kept.push((first, last));
                self.front += 1;
                continue;
            }
            if first < tick {
                self.kept.push((first, tick - 1));
            }
            if tick == last {
                self.front += 1;
            } else {
                self.remaining[self.front].0 = tick + 1;
            }
            break;
        }
        Ok(())
    }

    pub(super) fn finish_member(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if self.front != 0 || !self.kept.is_empty() {
            for &range in &self.remaining[self.front..] {
                control.check()?;
                account.work(1);
                self.kept.push(range);
            }
            std::mem::swap(&mut self.remaining, &mut self.kept);
            self.kept.clear();
            self.front = 0;
        }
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
        if self.remaining.is_empty() {
            return Ok(());
        }
        let mut labels =
            crate::absence::labels(&compiled.expression, self.argument, account, control)?;
        if drop_reserved {
            labels.retain_labels_checked(account, control, |label| {
                Ok::<_, Interrupted>(!crate::evaluator::metadata(&label.name))
            })?;
        }
        let labels = labels.views_checked(account, control)?;
        let grid = self.grid;
        let _one = OwnedSamples::new(account, 1);
        for &(first, last) in &self.remaining {
            // A fixed lookup decides presence once for the whole output clock.
            let last = if self.fixed {
                (grid.end_ms - grid.start_ms) / grid.interval_ms
            } else {
                last
            };
            for tick in first..=last {
                control.check()?;
                scheduled_output::emit_point(
                    sink,
                    0,
                    &labels,
                    SampleRef {
                        time_ms: grid.start_ms + tick * grid.interval_ms,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(1.0),
                    },
                    control,
                    account,
                )?;
                account.output(1);
            }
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
    fn missing_ticks_store_runs_and_combine_series_with_different_gaps() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let grid = Grid {
            start_ms: 0,
            end_ms: 1_000_000_000,
            interval_ms: 10,
        };
        let mut missing = MissingTicks::new(NodeId(0), grid, false, &account);
        for &time in &[0, 20, 40, 60, 80] {
            missing.present(time, &control, &account).unwrap();
        }
        missing.finish_member(&control, &account).unwrap();
        assert_eq!(
            &*missing.remaining,
            &[(1, 1), (3, 3), (5, 5), (7, 7), (9, 100_000_000)]
        );
        for &time in &[0, 10, 30, 50, 70, 80] {
            missing.present(time, &control, &account).unwrap();
        }
        missing.finish_member(&control, &account).unwrap();
        assert_eq!(&*missing.remaining, &[(9, 100_000_000)]);
        drop(missing);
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
