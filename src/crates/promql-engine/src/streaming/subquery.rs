// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::*;
use crate::{
    evaluator_roster::GroupDescriptor,
    sample_labels::SampleLabels,
    streaming::{SeriesReader, SeriesSource, computed_floats},
};
use std::cell::Cell;

#[derive(Clone, Copy)]
pub(super) struct Average {
    pub(super) node: NodeId,
    pub(super) schedule: WindowSchedule,
    pub(super) ring_capacity: usize,
    pub(super) first: i64,
    pub(super) last: i64,
}

struct Row<'a, S: crate::streaming::SeriesSource> {
    input: SeriesReader<S>,
    labels: SampleLabels<'a>,
    projected: bool,
}

pub(super) struct Consumer<'a, S: crate::streaming::SeriesSource> {
    spec: Average,
    rows: AccountedVec<Row<'a, S>>,
    slot: &'a Cell<Option<f64>>,
    prepared: &'a Prepared<'a>,
    account: &'a QueryAccounting,
    control: &'a Control,
    progress: PrimaryProgress<'a>,
    next: Option<i64>,
    pub(super) work: WindowWork,
}

impl Average {
    pub(super) fn open<'a>(
        self,
        child: TimeBounds,
        slot: &'a Cell<Option<f64>>,
        groups: &'a [GroupDescriptor],
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Result<Consumer<'a, impl SeriesSource + 'a>, ExecutionError> {
        let allocation = AllocationContext::new(account, MemoryKind::Workspace);
        // The range function consumes normalized aggregate labels and checks its own output key.
        let keys = projection_collisions(
            &[],
            LabelProjection::All,
            None,
            LabelProjection::DropReserved,
            false,
            |projection| {
                if groups.len() < 2 {
                    return Ok(false);
                }
                let mut hashes = AccountedVec::with_capacity_in(groups.len(), Some(&allocation));
                for group in groups {
                    hashes.push(crate::label_hash::full_filtered(
                        &group.labels,
                        control,
                        account,
                        |label| Ok(!label.value.is_empty() && projection.keeps(&label.name)),
                    )?);
                }
                Ok(!MergeGuard::new(hashes, control, account)?.is_empty())
            },
        )?;
        if keys.output {
            return Err(EvaluationError::Unsupported(
                "streaming groups have overlapping output labels",
            )
            .into());
        }
        let mut rows = AccountedVec::with_capacity_in(groups.len(), Some(&allocation));
        for group in groups {
            control.check()?;
            // The producer has completed this tick for every group, including those with no value.
            let input = computed_floats(
                child,
                self.ring_capacity,
                account,
                move |bounds, _, emit| {
                    if let Some(value) = slot.take() {
                        emit(bounds.end_ms, 0, value)?;
                    }
                    Ok(())
                },
            )?;
            rows.push(Row {
                input,
                labels: SampleLabels::aggregate(&group.labels, account, control)?,
                projected: false,
            });
        }
        Ok(Consumer {
            spec: self,
            rows,
            slot,
            prepared: scope.prepared,
            account,
            control,
            progress: PrimaryProgress::new(account, 0, true),
            next: Some(self.first),
            work: WindowWork::default(),
        })
    }
}

impl<S: SeriesSource> Consumer<'_, S> {
    pub(super) fn receive(
        &mut self,
        index: usize,
        time: i64,
        value: Option<f64>,
        vector_row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let row = &mut self.rows[index];
        self.slot.set(value);
        while row.input.scanned_to() != Some(time) {
            if row.input.next_until(time, vector_row)?.is_none() {
                break;
            }
        }
        Ok(())
    }

    pub(super) fn sync_resources(&mut self) {
        for row in &mut self.rows {
            row.input.sync_resources();
        }
    }

    pub(super) fn finish_before(
        &mut self,
        until: i64,
        _parent_row: &mut crate::streaming::Row,
        sink: &mut impl OutputSink,
    ) -> Result<(), ExecutionError> {
        while let Some(tick) = self.next.filter(|t| *t < until) {
            let mut vector_row = crate::streaming::Row::new(self.control, self.account);
            vector_row.begin()?;
            let tick_result: Result<(), ExecutionError> = (|| {
                for (id, row) in self.rows.iter_mut().enumerate() {
                    let lower = tick - self.spec.schedule.width + 1;
                    let start = lower.max(row.input.bounds().start_ms);
                    let mut fold = crate::range_reduce::NumericalFold::new(FoldKind::Avg)
                        .expect("average numerical fold");
                    let mut count = 0_u64;
                    crate::streaming::Vector::window(
                        &mut row.input,
                        start,
                        &mut vector_row,
                        &mut |point| {
                            let SampleValueRef::Float(value) = point.sample.value else {
                                unreachable!("computed group is a float")
                            };
                            fold.add(value);
                            count = count.saturating_add(1);
                            self.work.folds = self.work.folds.saturating_add(1);
                            Ok(std::ops::ControlFlow::Continue(()))
                        },
                    )?;
                    self.work.max_windows = self.work.max_windows.max(1);
                    if count != 0 {
                        let value = fold.finish(FoldKind::Avg);
                        self.progress.add(count);
                        self.prepared.sample_statistics_time(
                            self.spec.node,
                            tick,
                            self.control,
                            self.account,
                        )?;
                        if !row.projected {
                            row.labels
                                .drop_reserved(false, self.account, self.control)?;
                            row.projected = true;
                        }
                        let labels = row
                            .labels
                            .as_ref()
                            .views_checked(self.account, self.control)?;
                        let _sample = OwnedSamples::new(self.account, 1);
                        scheduled_output::emit_point(
                            sink,
                            id,
                            &labels,
                            SampleRef {
                                time_ms: tick,
                                start_time_ms: 0,
                                value: SampleValueRef::Float(value),
                            },
                            self.control,
                            self.account,
                        )?;
                        self.account.output(1);
                    }
                    let next = tick.checked_add(self.spec.schedule.step_ms);
                    if let (Some(next), Some(scanned)) = (next, row.input.scanned_to()) {
                        let released = (next - self.spec.schedule.width).min(scanned);
                        if row.input.keep_from().is_some_and(|first| first <= released) {
                            crate::streaming::Vector::release(
                                &mut row.input,
                                released.saturating_add(1),
                                &mut vector_row,
                            )?;
                        }
                    }
                }
                Ok(())
            })();
            for row in &mut self.rows {
                row.input.sync_resources();
            }
            vector_row.end();
            tick_result?;
            self.next = tick
                .checked_add(self.spec.schedule.step_ms)
                .filter(|t| *t <= self.spec.last);
        }
        Ok(())
    }
}
