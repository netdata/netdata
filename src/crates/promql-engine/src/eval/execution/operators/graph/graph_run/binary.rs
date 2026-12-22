// SPDX-License-Identifier: GPL-3.0-or-later
//! Current-tick vector Binary evaluation over the existing matcher protocol.
use super::*;
use crate::support::position_index::PositionIndex;

// A set emits an operand without changing its mark. If its child can finalize
// the mark later, retain the first contributing operand of each output series.
enum OutputNames {
    Marks(AccountedVec<bool>),
    Operands(AccountedVec<usize>),
}

impl OutputNames {
    fn get(&self, ordinal: usize) -> bool {
        match self {
            Self::Marks(marks) => marks[ordinal],
            Self::Operands(operands) => operands[ordinal] & 1 != 0,
        }
    }

    fn set_drop(&mut self, ordinal: usize) {
        match self {
            Self::Marks(marks) => marks[ordinal] = true,
            Self::Operands(entries) => entries[ordinal] |= 1,
        }
    }

    fn push(&mut self, drop_name: bool, side: usize, source: usize) {
        match self {
            Self::Marks(marks) => marks.push(drop_name),
            Self::Operands(entries) => {
                entries.push((source << 2) | (side << 1) | usize::from(drop_name))
            }
        }
    }
}

// Go returns the rows of a one-step evaluation as they are and leaves equal label sets to the final
// cleanup, so a parent must meet each of them under its own ordinal.
struct Copies {
    copy: usize,
    seen: usize,
}

/// The index key of a row, which of the equal rows of this tick it is, and its known ordinal.
fn locate(
    index: &PositionIndex,
    rows: &[OwnedLabels],
    copies: Option<&mut [Copies]>,
    labels: &OwnedLabels,
    hash: u64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(u64, usize, Option<usize>), Interrupted> {
    let Some(copies) = copies else {
        let same = |prior: usize| Ok(rows[prior].same(labels));
        return Ok((hash, 0, index.find(hash, same, control, account)?));
    };
    let find = |copies: &[Copies], key, copy| {
        let same = |prior: usize| Ok(copies[prior].copy == copy && rows[prior].same(labels));
        index.find(key, same, control, account)
    };
    let Some(first) = find(copies, hash, 0)? else {
        return Ok((hash, 0, None));
    };
    let copy = copies[first].seen;
    copies[first].seen += 1;
    if copy == 0 {
        return Ok((hash, 0, Some(first)));
    }
    // Each copy has its own key, so that many equal rows do not form one long probe chain.
    let key = hash ^ crate::model::label_hash::avalanche(copy as u64);
    Ok((key, copy, find(copies, key, copy)?))
}

pub(crate) struct BinaryState {
    pub(super) left: usize,
    pub(super) right: usize,
    matching: VectorMatching,
    operator: TokenKind,
    return_bool: bool,
    plan: crate::functions::binary::vector_matching::Plan,
    cache: crate::functions::binary::vector_matching::Cache,
    output: Option<TickVector>,
    output_labels: AccountedVec<OwnedLabels>,
    output_names: OutputNames,
    output_hashes: AccountedVec<u64>,
    output_index: PositionIndex,
    copies: Option<AccountedVec<Copies>>,
    clock: NodeClock,
    bounds: [usize; 2],
    matching_error: Option<AccountedBox<EvaluationError>>,
    complete: bool,
    fixed_complete: bool,
}

impl BinaryState {
    pub(crate) fn new<'r, 'q, Q: QueryProvider>(
        spec: &'r mut BinarySpec,
        runs: &mut Runs<'r, 'q, Q>,
        delayed: bool,
        clock: NodeClock,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let BinarySpec {
            left,
            right,
            operator,
            matching,
            return_bool,
            ..
        } = spec;
        let (child, children) = child_run(runs, *left);
        let inherit_left = operator.is_set() && child.mark_may_change(children);
        let left_rows = child.current_descriptors(control, account)?;
        let (child, children) = child_run(runs, *right);
        let inherit =
            inherit_left || *operator == TokenKind::LOR && child.mark_may_change(children);
        let right_rows = child.current_descriptors(control, account)?;
        let bounds = [left_rows.len(), right_rows.len()];
        let plan = crate::functions::binary::vector_matching::Plan::new(
            left_rows, right_rows, matching, control, account,
        )?;
        Ok(Self {
            left: *left,
            right: *right,
            matching: std::mem::take(matching),
            operator: *operator,
            return_bool: *return_bool,
            plan,
            cache: crate::functions::binary::vector_matching::Cache::new(account),
            output: None,
            output_labels: AccountedVec::new(account, MemoryKind::Workspace),
            output_names: if inherit {
                OutputNames::Operands(AccountedVec::new(account, MemoryKind::Workspace))
            } else {
                OutputNames::Marks(AccountedVec::new(account, MemoryKind::Workspace))
            },
            output_hashes: AccountedVec::new(account, MemoryKind::Workspace),
            output_index: PositionIndex::new(account),
            copies: (delayed && clock.one_step())
                .then(|| AccountedVec::new(account, MemoryKind::Workspace)),
            clock,
            bounds,
            matching_error: None,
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

    pub(crate) fn inherits_late_mark(&self) -> bool {
        matches!(self.output_names, OutputNames::Operands(_))
    }

    pub(crate) fn drop_name(&self, ordinal: usize) -> bool {
        self.output_names.get(ordinal)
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

    pub(crate) fn fixed_complete(&self) -> bool {
        self.fixed_complete && self.complete
    }

    pub(super) fn keeps_failure(&self) -> bool {
        self.matching_error.is_some()
    }

    pub(crate) fn finish<Q: QueryProvider>(
        &mut self,
        runs: &Runs<'_, '_, Q>,
        parent: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        if let Some(error) = self.matching_error.take() {
            let mut total = runs[self.left]
                .as_ref()
                .unwrap()
                .logical_units(runs, parent.plan.last);
            let right = runs[self.right]
                .as_ref()
                .unwrap()
                .logical_units(runs, parent.plan.last);
            crate::base::statistics::add_units(&mut total, right, parent.account);
            parent.progress.publish_total(total);
            return Err(error.into_inner().into());
        }
        if let OutputNames::Operands(entries) = &mut self.output_names {
            for entry in &mut **entries {
                parent.control.check()?;
                let child = if *entry & 2 == 0 {
                    &self.left
                } else {
                    &self.right
                };
                let child = runs[*child].as_ref().expect("set operand");
                let dropped = child.final_drop_name(runs, *entry >> 2, *entry & 1 != 0);
                *entry = (*entry & !1) | usize::from(dropped);
            }
        }
        Ok(())
    }

    pub(crate) fn rebind<Q: QueryProvider>(
        &mut self,
        runs: &mut Runs<'_, '_, Q>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let left_count = runs[self.left].as_ref().unwrap().cardinality();
        let right_count = runs[self.right].as_ref().unwrap().cardinality();
        if left_count == self.bounds[0] && right_count == self.bounds[1] {
            return Ok(());
        }
        if left_count < self.bounds[0] || right_count < self.bounds[1] {
            return Err(ExecutionError::Internal);
        }
        let left_rows = runs[self.left]
            .as_mut()
            .unwrap()
            .current_descriptors(control, account)?;
        let right_rows = runs[self.right]
            .as_mut()
            .unwrap()
            .current_descriptors(control, account)?;
        self.plan = crate::functions::binary::vector_matching::Plan::new(
            left_rows,
            right_rows,
            &self.matching,
            control,
            account,
        )?;
        self.cache = crate::functions::binary::vector_matching::Cache::new(account);
        self.bounds = [left_count, right_count];
        self.fixed_complete = false;
        Ok(())
    }

    pub(crate) fn evaluate<Q: QueryProvider>(
        &mut self,
        runs: &mut Runs<'_, '_, Q>,
        node: NodeId,
        time: i64,
        run: &mut FoldRun<'_>,
        left_owner: usize,
        right_owner: usize,
    ) -> Result<Produced, ExecutionError> {
        if self.matching_error.is_some() {
            return Ok(Produced::Vector(0));
        }
        self.rebind(runs, run.control, run.account)?;
        if self.fixed_complete && self.complete {
            self.output_mut().set_computed_time(time);
            return Ok(Produced::Vector(0));
        }
        let left_output = runs[self.left].as_ref().unwrap().output(left_owner);
        let right_output = runs[self.right].as_ref().unwrap().output(right_owner);
        let options = self.clock.options(run, time);
        let mut step = crate::functions::binary::vector_matching::Step::new(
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
        // A fixed join runs again at every step while an operand such as vector(1) does not count as complete.
        for copies in self.copies.iter_mut().flat_map(|copies| copies.iter_mut()) {
            run.control.check()?;
            copies.seen = 0;
        }
        let mut selected = (0, 0, false);
        loop {
            let action = match step.advance(options, &mut self.cache, run.control, run.account) {
                Ok(action) => action,
                // Go finishes both operand matrices before matching. The root clock keeps reading them.
                Err(error @ (EvaluationError::Invalid(_) | EvaluationError::Runtime(_)))
                    if !(runs[self.left].as_ref().unwrap().fixed
                        && runs[self.right].as_ref().unwrap().fixed) =>
                {
                    self.matching_error = Some(AccountedBox::new(
                        error,
                        &AllocationContext::new(run.account, MemoryKind::Workspace),
                    ));
                    output.samples.clear();
                    break;
                }
                Err(error) => return Err(error.into()),
            };
            match action {
                crate::functions::binary::vector_matching::Action::Child { side, position } => {
                    let input = if side == 0 { left_output } else { right_output };
                    if let Some(position) = position {
                        let sample = &input.samples[position];
                        selected = (
                            side,
                            sample.ordinal,
                            sample.drop_name
                                || (!options.delayed_name_removal
                                    && self.plan.sides[side].rows[sample.ordinal].drop_name),
                        );
                        let value = OwnedValue::from_sample_checked(
                            sample.value.as_ref(),
                            run.control,
                            run.account,
                            MemoryKind::Workspace,
                        )?;
                        step.receive(crate::base::statistics::ValueParts::new(value, run.account));
                    } else {
                        step.activate(
                            side,
                            input.samples.iter().map(|sample| sample.ordinal),
                            run.control,
                            run.account,
                        )?;
                    }
                }
                crate::functions::binary::vector_matching::Action::Sample {
                    labels,
                    hash,
                    parts,
                    drop_name,
                } => {
                    // A set chooses the current operand unchanged, including its name-removal mark.
                    let drop_name = if self.operator.is_set() {
                        selected.2
                    } else {
                        drop_name
                    };
                    let (key, copy, existing) = locate(
                        &self.output_index,
                        &self.output_labels,
                        self.copies.as_deref_mut(),
                        labels,
                        hash,
                        run.control,
                        run.account,
                    )?;
                    let ordinal = if let Some(ordinal) = existing {
                        // rangeEval fixes a set series' mark when its first point creates the series.
                        if !self.operator.is_set() {
                            if drop_name {
                                self.output_names.set_drop(ordinal);
                            }
                        }
                        ordinal
                    } else {
                        let ordinal = self.output_labels.len();
                        self.output_labels.push(labels.copy_checked(
                            run.account,
                            MemoryKind::Workspace,
                            run.control,
                        )?);
                        self.output_names.push(drop_name, selected.0, selected.1);
                        if let Some(copies) = &mut self.copies {
                            copies.push(Copies {
                                copy,
                                seen: usize::from(copy == 0),
                            });
                        }
                        self.output_hashes.push(key);
                        self.output_index.insert_new(
                            key,
                            ordinal,
                            |prior| Ok(self.output_hashes[prior]),
                            run.control,
                            run.account,
                        )?;
                        ordinal
                    };
                    let mut sample = TickSample::computed_value(ordinal, parts, time);
                    sample.drop_name = if self.operator.is_set() {
                        self.output_names.get(ordinal)
                    } else {
                        drop_name
                    };
                    output.samples.push(sample);
                }
                crate::functions::binary::vector_matching::Action::Done(diagnostic) => {
                    if let Some(crate::functions::binary::value::Diagnostic::Annotation(kind)) =
                        diagnostic
                    {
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
        output.set_request_time(time);
        self.output = Some(output);
        self.complete = true;
        self.fixed_complete = runs[self.left].as_ref().unwrap().fixed_complete()
            && runs[self.right].as_ref().unwrap().fixed_complete();
        Ok(Produced::Vector(0))
    }
}
