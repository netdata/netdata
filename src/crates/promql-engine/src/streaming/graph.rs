// SPDX-License-Identifier: GPL-3.0-or-later
//! Per-tick operator graph with owned current-tick vectors and no time-indexed storage.
use super::*;
use crate::streaming::Row;

pub(super) struct TickVector<'a> {
    pub(super) time_ms: i64,
    pub(super) samples: AccountedVec<crate::evaluator::EvaluatedSample<'a>>,
}

impl<'a> TickVector<'a> {
    pub(super) fn with_capacity(time_ms: i64, capacity: usize, account: &QueryAccounting) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        Self {
            time_ms,
            samples: AccountedVec::with_capacity_in(capacity, Some(&workspace)),
        }
    }
}

struct Node {
    operation: Operation,
}

enum Operation {
    RawAggregate(Plan),
}

pub(in crate::execution) struct Graph {
    nodes: AccountedVec<Node>,
    root: usize,
}

impl Graph {
    pub(super) fn raw(plan: Plan, account: &QueryAccounting) -> Self {
        let mut nodes = AccountedVec::new(account, MemoryKind::Workspace);
        nodes.push(Node {
            operation: Operation::RawAggregate(plan),
        });
        Self { nodes, root: 0 }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &mut self,
        compiled: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let plan = match &self.nodes[self.root].operation {
            Operation::RawAggregate(plan) => plan,
        };
        scope
            .prepared
            .activate(scope.prepared.evaluator_header(), control, account)?;
        let mut notes = catalog
            .expand(plan.selector, control, account)
            .map_err(|failure| {
                *annotations = failure.annotations.finish();
                failure.error
            })?;
        let result = (|| {
            if plan.keys_collide(false, catalog, control, account)? {
                return Err(EvaluationError::Unsupported(
                    "streaming output has overlapping label keys",
                )
                .into());
            }
            let progress = PrimaryProgress::new(account, 0, plan.fixed.is_none());
            let mut run = FoldRun {
                plan,
                compiled,
                scope,
                progress: &progress,
                notes: &mut notes,
                map_effects: MapEffects::new_request(
                    &[],
                    compiled,
                    scope.prepared,
                    plan.map_grid,
                    control,
                    account,
                )?,
                control,
                account,
                work: WindowWork::default(),
            };
            catalog.with_roster(plan.selector, |roster| -> Result<(), ExecutionError> {
                if roster.is_empty() {
                    return Ok(());
                }
                let (descriptors, members) = plan.prepare_group_members::<group::RawSelector, Q>(
                    plan.aggregate.expect("raw aggregate"),
                    roster,
                    &mut run,
                    (),
                )?;
                let mut aggregate: group::RawAggregate<'_, '_, '_, Q> = group::RawAggregate::new(
                    plan,
                    plan.aggregate.expect("raw aggregate"),
                    roster,
                    scope.data_bounds,
                    account,
                    &mut run,
                    &descriptors,
                    members,
                )?;
                while let Some(time) = aggregate.next_tick() {
                    let mut row = Row::new(control, account);
                    row.begin()?;
                    let tick_result = (|| {
                        let vector = aggregate.evaluate(plan, time, &mut run, &mut row, sink)?;
                        if plan.fixed.is_some() {
                            let index = (time - plan.first) / plan.schedule.step_ms;
                            scope
                                .prepared
                                .statistics_index(plan.fold, index, control, account)?;
                        }
                        for sample in &mut vector.samples {
                            let labels = sample.labels.as_ref().views_checked(account, control)?;
                            scheduled_output::emit_point(
                                sink,
                                sample.ordinal,
                                &labels,
                                SampleRef {
                                    time_ms: vector.time_ms,
                                    start_time_ms: 0,
                                    value: sample.value.as_ref(),
                                },
                                control,
                                account,
                            )?;
                            account.output(1);
                        }
                        Ok::<(), ExecutionError>(())
                    })();
                    aggregate.sync_resources();
                    row.end();
                    tick_result?;
                }
                Ok(())
            })?;
            if let Some(fixed) = plan.fixed {
                account.queryable_samples(crate::statistics::repeated_units(
                    progress.units(),
                    fixed.copies,
                    account,
                ));
            }
            catalog.query().forward_range_work(
                run.work.folds,
                run.work.max_windows,
                run.work.max_resets,
            );
            run.map_effects.finish(run.notes)
        })();
        // Raw aggregation has no rewritten-label path; the outer wrapper clears provider-read notes.
        *annotations = notes.finish();
        result
    }
}
