// SPDX-License-Identifier: GPL-3.0-or-later
//! Feed completed group ticks through computed-series readers to an independent outer clock.
use super::*;
use crate::{
    evaluator_roster::GroupDescriptor,
    result::OwnedLabels,
    sample_labels::SampleLabels,
    storage::LabelRef,
    streaming::{DirectFloatReader, direct_floats},
};

#[derive(Clone, Copy)]
pub(super) struct Average {
    pub(super) node: NodeId,
    pub(super) schedule: WindowSchedule,
    pub(super) ring_capacity: usize,
    pub(super) first: i64,
    pub(super) last: i64,
}

struct Row<'a> {
    input: DirectFloatReader,
    labels: SampleLabels<'a>,
    projected: bool,
}

struct Dynamic {
    bounds: TimeBounds,
    // Cache ordinal -> stable consumer row. Several raw identities may alias after projection.
    bindings: AccountedVec<usize>,
    identities: crate::position_index::PositionIndex,
    hashes: AccountedVec<u64>,
    // One value per consumer row for the current inner tick; cleared as each row advances.
    values: AccountedVec<Option<f64>>,
}

pub(super) struct Consumer<'a> {
    spec: Average,
    rows: AccountedVec<Row<'a>>,
    prepared: &'a Prepared<'a>,
    account: &'a QueryAccounting,
    control: &'a Control,
    progress: PrimaryProgress<'a>,
    next: Option<i64>,
    dynamic: Option<Dynamic>,
    pub(super) work: WindowWork,
}

impl Average {
    pub(super) fn open<'a>(
        self,
        child: TimeBounds,
        groups: &'a [GroupDescriptor],
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Result<Consumer<'a>, ExecutionError> {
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
            rows.push(Row {
                input: direct_floats(child, self.ring_capacity, account)?,
                labels: SampleLabels::aggregate(&group.labels, account, control)?,
                projected: false,
            });
        }
        Ok(Consumer::new(
            self, rows, child, scope, control, account, false,
        ))
    }

    pub(super) fn open_dynamic<'a>(
        self,
        child: TimeBounds,
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Consumer<'a> {
        Consumer::new(
            self,
            AccountedVec::new(account, MemoryKind::Workspace),
            child,
            scope,
            control,
            account,
            true,
        )
    }
}

impl<'a> Consumer<'a> {
    fn new(
        spec: Average,
        rows: AccountedVec<Row<'a>>,
        child: TimeBounds,
        scope: EvaluationScope<'a>,
        control: &'a Control,
        account: &'a QueryAccounting,
        dynamic: bool,
    ) -> Self {
        let dynamic = dynamic.then(|| Dynamic {
            bounds: child,
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            identities: crate::position_index::PositionIndex::new(account),
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            values: AccountedVec::new(account, MemoryKind::Workspace),
        });
        Self {
            spec,
            rows,
            prepared: scope.prepared,
            account,
            control,
            progress: PrimaryProgress::new(account, 0, true),
            next: Some(spec.first),
            dynamic,
            work: WindowWork::default(),
        }
    }

    pub(super) fn receive(
        &mut self,
        index: usize,
        time: i64,
        value: Option<f64>,
        vector_row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        self.rows[index].input.produce(time, value, vector_row)
    }

    /// Bind one generated input identity without retaining a reference into its cache.
    pub(super) fn stage_dynamic<'s>(
        &mut self,
        ordinal: usize,
        value: Option<f64>,
        source: impl FnOnce() -> Result<AccountedVec<LabelRef<'s>>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let control = self.control;
        let account = self.account;
        let Self { rows, dynamic, .. } = self;
        let dynamic = dynamic.as_mut().expect("dynamic consumer");
        while dynamic.bindings.len() <= ordinal {
            dynamic.bindings.push(usize::MAX);
        }
        let row = if dynamic.bindings[ordinal] != usize::MAX {
            dynamic.bindings[ordinal]
        } else {
            let source = source()?;
            let mut labels =
                OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
            crate::evaluator::drop_reserved(&mut labels, false, account, control)?;
            let hash = crate::label_hash::full(&labels, control, account)?;
            let found = dynamic.identities.find(
                hash,
                |prior| {
                    crate::binary_labels::same(
                        rows[prior].labels.as_ref(),
                        &labels,
                        control,
                        account,
                    )
                },
                control,
                account,
            )?;
            let row = if let Some(row) = found {
                row
            } else {
                // First-appearance allocation retains the existing constructor control boundary.
                control.check()?;
                let row = rows.len();
                rows.push(Row {
                    input: direct_floats(dynamic.bounds, self.spec.ring_capacity, account)?,
                    labels: SampleLabels::Owned(labels),
                    projected: true,
                });
                dynamic.values.push(None);
                dynamic.hashes.push(hash);
                dynamic.identities.insert_new(
                    hash,
                    row,
                    |prior| Ok(dynamic.hashes[prior]),
                    control,
                    account,
                )?;
                row
            };
            dynamic.bindings[ordinal] = row;
            row
        };
        if let Some(value) = value {
            if dynamic.values[row].is_some() {
                control.check()?;
                return Err(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset",
                )
                .into());
            }
            dynamic.values[row] = Some(value);
        }
        Ok(())
    }

    /// Produce every known row once, including absent series and post-projection aliases.
    pub(super) fn finish_dynamic_tick(
        &mut self,
        time: i64,
        vector_row: &mut crate::streaming::Row,
    ) -> Result<(), ExecutionError> {
        let dynamic = self.dynamic.as_mut().expect("dynamic consumer");
        for (ordinal, row) in self.rows.iter_mut().enumerate() {
            row.input
                .produce(time, dynamic.values[ordinal].take(), vector_row)?;
        }
        Ok(())
    }

    pub(super) fn sync_resources(&mut self) {
        for row in &mut *self.rows {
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
            for row in &mut *self.rows {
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

    pub(super) fn finish(&mut self, sink: &mut impl OutputSink) -> Result<(), ExecutionError> {
        let mut row = crate::streaming::Row::new(self.control, self.account);
        self.finish_before(self.spec.last.saturating_add(1), &mut row, sink)
    }
}
