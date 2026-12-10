// SPDX-License-Identifier: GPL-3.0-or-later
//! Current-tick vector Binary evaluation over the existing matcher protocol.
use super::*;
use crate::position_index::PositionIndex;

struct Publication {
    ids: AccountedVec<usize>,
    labels: AccountedVec<OwnedLabels>,
    hashes: AccountedVec<u64>,
    index: PositionIndex,
    stamps: AccountedVec<u64>,
    generation: u64,
}

impl Publication {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            ids: AccountedVec::new(account, MemoryKind::Workspace),
            labels: AccountedVec::new(account, MemoryKind::Workspace),
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
            stamps: AccountedVec::new(account, MemoryKind::Workspace),
            generation: 0,
        }
    }

    fn begin(&mut self) {
        self.generation = match self.generation.checked_add(1) {
            Some(generation) => generation,
            None => {
                self.stamps.fill(0);
                1
            }
        };
    }

    fn check(&mut self, id: usize, control: &Control) -> Result<(), ExecutionError> {
        if self.stamps[id] == self.generation {
            control.check()?;
            return Err(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset",
            )
            .into());
        }
        self.stamps[id] = self.generation;
        Ok(())
    }
}

pub(crate) struct BinaryState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    left: AccountedBox<GraphRun<'r, 'q, Q>>,
    right: AccountedBox<GraphRun<'r, 'q, Q>>,
    matching: VectorMatching,
    operator: TokenKind,
    return_bool: bool,
    plan: crate::vector_matching::Plan,
    cache: std::cell::RefCell<crate::vector_matching::Cache>,
    output: Option<TickVector>,
    empty_labels: OwnedLabels,
    output_labels: AccountedVec<OwnedLabels>,
    output_drop_names: AccountedVec<bool>,
    publication: Option<AccountedBox<Publication>>,
    output_hashes: AccountedVec<u64>,
    output_index: PositionIndex,
    positions: [AccountedVec<usize>; 2],
    bounds: [usize; 2],
    complete: bool,
    fixed_complete: bool,
}

impl<'r, 'q, Q> BinaryState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(crate) fn new<'a>(
        spec: &'r mut BinarySpec<'q>,
        compiled: &'r CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &mut std::slice::IterMut<'r, graph_run::ChainResources<'a>>,
        tables: &mut std::slice::IterMut<'r, graph_run::ChainTables<'r>>,
        rosters: &mut std::slice::Iter<'r, crate::query_catalog::RosterView<'r, 'q, Q>>,
    ) -> Result<Self, ExecutionError>
    where
        'a: 'r,
    {
        let BinarySpec {
            ast: _,
            left,
            right,
            operator,
            matching,
            return_bool,
        } = spec;
        let left = GraphRun::new(
            left, compiled, catalog, scope, control, account, resources, tables, rosters, true,
        )?;
        let right = GraphRun::new(
            right, compiled, catalog, scope, control, account, resources, tables, rosters, true,
        )?;
        if left.outer.is_some() || right.outer.is_some() {
            return Err(EvaluationError::Unsupported(
                "binary over subqueries is admitted by the subquery tranche",
            )
            .into());
        }
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut left = AccountedBox::new(left, &workspace);
        let mut right = AccountedBox::new(right, &workspace);
        let left_rows = left.current_descriptors(control, account)?;
        let right_rows = right.current_descriptors(control, account)?;
        let bounds = [left_rows.len(), right_rows.len()];
        let plan =
            crate::vector_matching::Plan::new(left_rows, right_rows, matching, control, account)?;
        Ok(Self {
            left,
            right,
            matching: std::mem::replace(matching, VectorMatching::default()),
            operator: *operator,
            return_bool: *return_bool,
            plan,
            cache: std::cell::RefCell::new(crate::vector_matching::Cache::new(account)),
            output: None,
            empty_labels: OwnedLabels::new(account, MemoryKind::Workspace),
            output_labels: AccountedVec::new(account, MemoryKind::Workspace),
            output_drop_names: AccountedVec::new(account, MemoryKind::Workspace),
            publication: None,
            output_hashes: AccountedVec::new(account, MemoryKind::Workspace),
            output_index: PositionIndex::new(account),
            positions: [
                AccountedVec::new(account, MemoryKind::Workspace),
                AccountedVec::new(account, MemoryKind::Workspace),
            ],
            bounds,
            complete: false,
            fixed_complete: false,
        })
    }

    pub(crate) fn labels(
        &self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        self.output_labels[ordinal]
            .views_checked(account, control)
            .map_err(Into::into)
    }

    pub(crate) fn drop_name(&self, ordinal: usize) -> bool {
        self.output_drop_names[ordinal]
    }

    pub(crate) fn begin_publication(&mut self, account: &QueryAccounting) {
        let publication = self.publication.get_or_insert_with(|| {
            AccountedBox::new(
                Publication::new(account),
                &AllocationContext::new(account, MemoryKind::Workspace),
            )
        });
        publication.begin();
    }

    pub(crate) fn publication_labels(
        &mut self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(usize, AccountedVec<LabelRef<'_>>), ExecutionError> {
        let output_labels = &self.output_labels;
        let output_drop_names = &self.output_drop_names;
        let publication = self.publication.as_deref_mut().expect("publication began");
        let id = if let Some(id) = publication.ids.get(ordinal).copied()
            && id != usize::MAX
        {
            id
        } else {
            let source = output_labels[ordinal].views_checked(account, control)?;
            let mut labels =
                OwnedLabels::copy_from_checked(&source, account, MemoryKind::Workspace, control)?;
            if output_drop_names[ordinal] {
                crate::evaluator::drop_reserved(&mut labels, false, account, control)?;
            }
            let hash = crate::label_hash::full(&labels, control, account)?;
            let id = if let Some(id) = publication.index.find(
                hash,
                |prior| Ok(publication.labels[prior].same(&labels)),
                control,
                account,
            )? {
                id
            } else {
                let id = publication.labels.len();
                publication.labels.push(labels);
                publication.hashes.push(hash);
                publication.stamps.push(0);
                publication.index.insert_new(
                    hash,
                    id,
                    |prior| Ok(publication.hashes[prior]),
                    control,
                    account,
                )?;
                id
            };
            publication.ids.resize(ordinal + 1, usize::MAX);
            publication.ids[ordinal] = id;
            id
        };
        publication.check(id, control)?;
        let labels = publication.labels[id]
            .views_checked(account, control)
            .map_err(ExecutionError::from)?;
        Ok((id, labels))
    }

    pub(crate) fn cardinality(&self) -> usize {
        self.output_labels.len()
    }

    pub(crate) fn output(&self) -> &TickVector {
        self.output.as_ref().expect("binary output")
    }

    pub(crate) fn output_mut(&mut self) -> &mut TickVector {
        self.output.as_mut().expect("binary output")
    }

    pub(crate) fn take_output(&mut self) -> TickVector {
        self.output.take().expect("binary output")
    }

    pub(crate) fn restore_output(&mut self, output: TickVector) {
        self.output = Some(output);
    }

    pub(crate) fn logical_units(&self, time: i64) -> u64 {
        let mut total = self.left.logical_units(time);
        crate::statistics::add_units(
            &mut total,
            self.right.logical_units(time),
            self.left.run.account,
        );
        total
    }

    pub(crate) fn failure_units(&self, time: i64) -> Option<u64> {
        if let Some(units) = self.left.failure_units(time) {
            return Some(units);
        }
        let right = self.right.failure_units(time)?;
        let mut total = self.left.logical_units(time);
        crate::statistics::add_units(&mut total, right, self.left.run.account);
        Some(total)
    }

    pub(crate) fn sync_resources(&mut self) {
        self.left.sync_resources();
        self.right.sync_resources();
    }

    pub(crate) fn fixed_complete(&self) -> bool {
        self.fixed_complete && self.complete
    }

    pub(crate) fn finish(&mut self, parent: &mut FoldRun<'_>) -> Result<(), ExecutionError> {
        let left_result = self.left.finish_nested(true);
        let left_notes = self.left.merge_notes(parent);
        left_result?;
        left_notes?;
        let right_result = self.right.finish_nested(true);
        let right_notes = self.right.merge_notes(parent);
        right_result?;
        right_notes
    }

    pub(crate) fn current_descriptors(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<crate::evaluator_roster::Descriptor>, ExecutionError> {
        let count = self
            .output
            .as_ref()
            .map_or(0, |output| output.samples.len());
        let mut rows = AccountedVec::with_capacity_in(
            count,
            Some(&AllocationContext::new(account, MemoryKind::Workspace)),
        );
        for ordinal in 0..count {
            let labels = self.output_labels[ordinal].views_checked(account, control)?;
            let owned =
                OwnedLabels::copy_from_checked(&labels, account, MemoryKind::Workspace, control)?;
            let hash = crate::label_hash::full(&owned, control, account)?;
            rows.push(crate::evaluator_roster::Descriptor {
                labels: owned,
                ordinal,
                hash,
                drop_name: false,
                first_order: ordinal,
                sources: 0..0,
                kinds: 3,
                heads: Default::default(),
            });
        }
        Ok(rows)
    }

    pub(crate) fn rebind(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let left_count = self.left.cardinality();
        let right_count = self.right.cardinality();
        if left_count == self.bounds[0] && right_count == self.bounds[1] {
            return Ok(());
        }
        if left_count < self.bounds[0] || right_count < self.bounds[1] {
            return Err(ExecutionError::Internal);
        }
        let left_rows = self.left.current_descriptors(control, account)?;
        let right_rows = self.right.current_descriptors(control, account)?;
        self.plan = crate::vector_matching::Plan::new(
            left_rows,
            right_rows,
            &self.matching,
            control,
            account,
        )?;
        self.cache = std::cell::RefCell::new(crate::vector_matching::Cache::new(account));
        self.bounds = [left_count, right_count];
        self.fixed_complete = false;
        Ok(())
    }

    pub(crate) fn feed(
        plan: &crate::vector_matching::Plan,
        step: &mut crate::vector_matching::Step<'_>,
        side: usize,
        input: &TickVector,
        position: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let sample = &input.samples[position];
        let labels = &plan.sides[side].rows[sample.ordinal].labels;
        let value = OwnedValue::from_sample_checked(
            sample.value.as_ref(),
            control,
            account,
            MemoryKind::Workspace,
        )?;
        step.receive(
            crate::evaluator::EvaluatedSample {
                ordinal: sample.ordinal,
                labels: crate::sample_labels::SampleLabels::Borrowed(labels),
                float_samples: crate::statistics::hold_float(account, value.as_ref()),
                value,
                source_time_ms: sample.source_time_ms,
                source_start_time_ms: sample.source_start_time_ms,
                drop_name: sample.drop_name,
            },
            control,
            account,
        )?;
        Ok(())
    }

    pub(crate) fn evaluate(
        &mut self,
        node: NodeId,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<Produced, ExecutionError> {
        let left_result = self.left.evaluate_tick(time, row);
        let left_notes = self.left.merge_notes(run);
        let left = left_result?;
        left_notes?;
        let right_result = self.right.evaluate_tick(time, row);
        let right_notes = self.right.merge_notes(run);
        let right = right_result?;
        right_notes?;
        let Produced::Vector(left_owner) = left else {
            return Err(ExecutionError::Internal);
        };
        let Produced::Vector(right_owner) = right else {
            return Err(ExecutionError::Internal);
        };
        self.rebind(run.control, run.account)?;
        if self.fixed_complete && self.complete {
            self.output_mut().set_computed_time(time);
            return Ok(Produced::Vector(0));
        }
        self.positions[0].clear();
        self.positions[1].clear();
        self.positions[0].resize(self.left.cardinality(), usize::MAX);
        self.positions[0].fill(usize::MAX);
        self.positions[1].resize(self.right.cardinality(), usize::MAX);
        self.positions[1].fill(usize::MAX);
        let left_output = self.left.output(left_owner);
        for (position, sample) in left_output.samples.iter().enumerate() {
            self.positions[0][sample.ordinal] = position;
        }
        let right_output = self.right.output(right_owner);
        for (position, sample) in right_output.samples.iter().enumerate() {
            self.positions[1][sample.ordinal] = position;
        }
        let options = crate::evaluator::EvaluationOptions {
            time_ms: time,
            start_ms: scope_start(run),
            end_ms: scope_end(run),
            step_ms: run.plan.schedule.step_ms,
            lookback_ms: run.compiled.options.lookback_ms,
            start_timestamps: run.compiled.options.start_timestamps,
            delayed_name_removal: run.compiled.options.delayed_name_removal,
        };
        let mut step = crate::vector_matching::Step::new(
            &self.plan,
            &self.matching,
            self.operator,
            self.return_bool,
            run.account,
        );
        let mut output = self.output.take().unwrap_or_else(|| {
            TickVector::with_capacity(time, self.output_labels.len(), run.account)
        });
        output.samples.clear();
        loop {
            let action = step.advance(
                node,
                options,
                Some(crate::vector_matching::Preparation {
                    node,
                    cache: &self.cache,
                }),
                None,
                run.control,
                run.account,
            )?;
            match action {
                crate::vector_matching::Action::Child { side, ordinal } => {
                    let ordinal = ordinal.copied();
                    let input = if side == 0 { left_output } else { right_output };
                    if let Some(ordinal) = ordinal {
                        let position = self.positions[side][ordinal];
                        if position != usize::MAX {
                            Self::feed(
                                &self.plan,
                                &mut step,
                                side,
                                input,
                                position,
                                run.control,
                                run.account,
                            )?;
                        }
                    } else {
                        for position in 0..input.samples.len() {
                            Self::feed(
                                &self.plan,
                                &mut step,
                                side,
                                input,
                                position,
                                run.control,
                                run.account,
                            )?;
                        }
                    }
                }
                crate::vector_matching::Action::Sample(mut sample) => {
                    let labels = std::mem::replace(
                        &mut sample.labels,
                        crate::sample_labels::SampleLabels::Borrowed(&self.empty_labels),
                    )
                    .into_owned(run.account, run.control)?;
                    let hash = crate::label_hash::full(&labels, run.control, run.account)?;
                    let drop_name = sample.drop_name;
                    let ordinal = if let Some(ordinal) = self.output_index.find(
                        hash,
                        |prior| Ok(self.output_labels[prior].same(&labels)),
                        run.control,
                        run.account,
                    )? {
                        self.output_drop_names[ordinal] |= drop_name;
                        ordinal
                    } else {
                        let ordinal = self.output_labels.len();
                        self.output_labels.push(labels);
                        self.output_drop_names.push(drop_name);
                        self.output_hashes.push(hash);
                        self.output_index.insert_new(
                            hash,
                            ordinal,
                            |prior| Ok(self.output_hashes[prior]),
                            run.control,
                            run.account,
                        )?;
                        ordinal
                    };
                    let mut sample = TickSample::computed(sample);
                    sample.ordinal = ordinal;
                    output.samples.push(sample);
                }
                crate::vector_matching::Action::Done(diagnostic) => {
                    if let Some(crate::binary_value::Diagnostic::Annotation(kind)) = diagnostic {
                        run.notes.add(
                            kind,
                            b"",
                            run.compiled.expression.arena[node].span,
                            &run.compiled.expression.source,
                            run.control,
                            run.account,
                        )?;
                    }
                    break;
                }
            }
        }
        output.set_computed_time(time);
        self.output = Some(output);
        self.complete = true;
        self.fixed_complete = self.left.fixed_complete() && self.right.fixed_complete();
        Ok(Produced::Vector(0))
    }
}
