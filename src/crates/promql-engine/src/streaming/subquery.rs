// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::*;
use crate::{
    evaluator_roster::GroupDescriptor,
    sample_labels::SampleLabels,
    streaming::{SeriesReader, SeriesSource, computed_floats},
};
use std::cell::Cell;

const AVG: RollingOperator = RollingOperator::Numeric(FoldKind::Avg);

#[derive(Clone, Copy)]
pub(super) struct Average {
    pub(super) node: NodeId,
    pub(super) schedule: WindowSchedule,
    pub(super) first: i64,
    pub(super) last: i64,
}

struct Row<'a, S: crate::streaming::SeriesSource> {
    input: SeriesReader<S>,
    labels: SampleLabels<'a>,
    projected: bool,
    windows: Windows,
    captures: OwnedSamples,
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
            let input = computed_floats(child, account, move |bounds, _, emit| {
                if let Some(value) = slot.take() {
                    emit(bounds.end_ms, 0, value)?;
                }
                Ok(())
            })?;
            rows.push(Row {
                input,
                labels: SampleLabels::aggregate(&group.labels, account, control)?,
                projected: false,
                windows: Windows::new(account),
                captures: OwnedSamples::new(account, 0),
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
    ) -> Result<(), ExecutionError> {
        let row = &mut self.rows[index];
        self.slot.set(value);
        row.input
            .advance_to(time, self.control, self.account, |sample, _| {
                let SampleValueRef::Float(value) = sample.value else {
                    unreachable!("computed group is a float")
                };
                row.windows.receive(
                    crate::range_float::Point::from_sample(sample, value, false),
                    TimeBounds {
                        start_ms: self.spec.first,
                        end_ms: self.spec.last,
                    },
                    self.spec.schedule,
                    AVG,
                    self.control,
                    &mut row.captures,
                    &mut self.work,
                )
            })?;
        // The rolling summary now owns everything the outer windows need from this point.
        row.input
            .release_through(time, self.control, self.account)?;
        Ok(())
    }

    pub(super) fn finish_before(
        &mut self,
        until: i64,
        sink: &mut impl OutputSink,
    ) -> Result<(), ExecutionError> {
        while let Some(tick) = self.next.filter(|t| *t < until) {
            for (id, row) in self.rows.iter_mut().enumerate() {
                self.control.check()?;
                row.windows.finish_before(
                    tick + 1,
                    self.spec.schedule,
                    AVG,
                    self.control,
                    &mut row.captures,
                    &mut |t, value, count, _| {
                        self.progress.add(count);
                        self.prepared.sample_statistics_time(
                            self.spec.node,
                            t,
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
                                time_ms: t,
                                start_time_ms: 0,
                                value: SampleValueRef::Float(
                                    value.expect("occupied average window"),
                                ),
                            },
                            self.control,
                            self.account,
                        )?;
                        self.account.output(1);
                        Ok(())
                    },
                )?;
            }
            self.next = tick
                .checked_add(self.spec.schedule.step_ms)
                .filter(|t| *t <= self.spec.last);
        }
        Ok(())
    }
}
