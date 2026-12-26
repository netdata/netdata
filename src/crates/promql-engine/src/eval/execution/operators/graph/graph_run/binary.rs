// SPDX-License-Identifier: GPL-3.0-or-later
//! Current-tick vector Binary evaluation over the existing matcher protocol.
use super::*;
use crate::functions::binary::vector_matching;
use crate::histogram::work::HistogramWork;
use crate::support::position_index::PositionIndex;

// A set emits an operand without changing its mark. If its child can finalize
// the mark later, retain the first contributing operand of each output series.
enum OutputNames {
    Marks(Vec<bool>),
    Operands(Vec<usize>),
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
    labels: &[LabelRef<'_>],
    hash: u64,
    account: &QueryAccounting,
) -> (u64, usize, Option<usize>) {
    let Some(copies) = copies else {
        let same = |prior: usize| rows[prior].same(labels);
        return (hash, 0, index.find(hash, same, account));
    };
    let find = |copies: &[Copies], key, copy| {
        let same = |prior: usize| copies[prior].copy == copy && rows[prior].same(labels);
        index.find(key, same, account)
    };
    let Some(first) = find(copies, hash, 0) else {
        return (hash, 0, None);
    };
    let copy = copies[first].seen;
    copies[first].seen += 1;
    if copy == 0 {
        return (hash, 0, Some(first));
    }
    // Each copy has its own key, so that many equal rows do not form one long probe chain.
    let key = hash ^ crate::model::label_hash::avalanche(copy as u64);
    (key, copy, find(copies, key, copy))
}

/// The labels of the operands that cannot lend them. Few joins have one, and every node of a graph has the size of
/// the largest kind of node.
type HeldLabels = Option<Box<[Vec<OwnedLabels>; 2]>>;

/// Reads the rows of the two operands. Most operands keep the labels of their rows as long as the query runs, so the
/// join keeps no copy.
struct Operands<'a, 'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    children: [&'a GraphRun<'r, 'q, Q>; 2],
    held: &'a HeldLabels,
}

impl<'a, Q: QueryProvider> vector_matching::Operands<'a> for Operands<'a, '_, '_, Q> {
    fn available(&self, side: usize, row: usize) -> bool {
        self.children[side].available(row)
    }

    fn labels(&self, side: usize, row: usize) -> Vec<LabelRef<'a>> {
        let held = self.held.as_ref().and_then(|held| held[side].get(row));
        match held {
            Some(labels) => labels.views(),
            None => self.children[side].lent_labels(row),
        }
    }
}

pub(crate) struct BinaryState {
    pub(super) left: usize,
    pub(super) right: usize,
    matching: VectorMatching,
    operator: TokenKind,
    return_bool: bool,
    held: HeldLabels,
    plan: vector_matching::Plan,
    cache: vector_matching::Cache,
    output: Option<TickVector>,
    output_labels: Vec<OwnedLabels>,
    output_names: OutputNames,
    output_hashes: Vec<u64>,
    output_index: PositionIndex,
    copies: Option<Vec<Copies>>,
    clock: NodeClock,
    matching_error: Option<Box<EvaluationError>>,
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
        let (child, children) = child_run(runs, *right);
        let inherit =
            inherit_left || *operator == TokenKind::LOR && child.mark_may_change(children);
        let mut state = Self {
            left: *left,
            right: *right,
            matching: std::mem::take(matching),
            operator: *operator,
            return_bool: *return_bool,
            held: None,
            plan: vector_matching::Plan::new(),
            cache: vector_matching::Cache::new(),
            output: None,
            output_labels: Vec::new(),
            output_names: if inherit {
                OutputNames::Operands(Vec::new())
            } else {
                OutputNames::Marks(Vec::new())
            },
            output_hashes: Vec::new(),
            output_index: PositionIndex::new(),
            copies: (delayed && clock.one_step()).then(Vec::new),
            clock,
            matching_error: None,
            complete: false,
            fixed_complete: false,
        };
        state.rebind(runs, control, account)?;
        Ok(state)
    }

    pub(crate) fn labels(&self, ordinal: usize) -> &OwnedLabels {
        &self.output_labels[ordinal]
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
            return Err((*error).into());
        }
        if let OutputNames::Operands(entries) = &mut self.output_names {
            for entry in &mut **entries {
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
        let counts = [self.left, self.right].map(|id| runs[id].as_ref().unwrap().cardinality());
        let bounds = [0, 1].map(|side| self.plan.rows(side));
        if counts == bounds {
            return Ok(());
        }
        if counts[0] < bounds[0] || counts[1] < bounds[1] {
            return Err(ExecutionError::Internal);
        }
        for (side, id) in [self.left, self.right].into_iter().enumerate() {
            let child = runs[id].as_mut().unwrap();
            if counts[side] > bounds[side] && !child.lends_labels() {
                child.copy_labels(&mut self.held.get_or_insert_default()[side], account)?;
            }
            let operands = Operands {
                children: [self.left, self.right].map(|id| runs[id].as_ref().unwrap()),
                held: &self.held,
            };
            self.plan.append_rows(
                side,
                counts[side],
                &operands,
                &self.matching,
                control,
                account,
            )?;
        }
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
        let operands = Operands {
            children: [self.left, self.right].map(|id| runs[id].as_ref().unwrap()),
            held: &self.held,
        };
        let mut step = vector_matching::Step::new(
            &self.plan,
            &operands,
            &self.matching,
            self.operator,
            self.return_bool,
        );
        let mut output = self
            .output
            .take()
            .unwrap_or_else(|| TickVector::with_capacity(time, self.output_labels.len()));
        output.samples.clear();
        // A fixed join runs again at every step while an operand such as vector(1) does not count as complete.
        for copies in self.copies.iter_mut().flat_map(|copies| copies.iter_mut()) {
            copies.seen = 0;
        }
        let mut selected = (0, 0, false);
        let stride = crate::storage::ControlStride::new(run.control);
        loop {
            stride.step()?;
            let action = match step.advance(options, &mut self.cache, run.account) {
                Ok(action) => action,
                // Go finishes both operand matrices before matching. The root clock keeps reading them.
                Err(error @ (EvaluationError::Invalid(_) | EvaluationError::Runtime(_)))
                    if !(runs[self.left].as_ref().unwrap().fixed
                        && runs[self.right].as_ref().unwrap().fixed) =>
                {
                    self.matching_error = Some(Box::new(error));
                    output.samples.clear();
                    break;
                }
                Err(error) => return Err(error.into()),
            };
            match action {
                vector_matching::Action::Child { side, position } => {
                    let input = if side == 0 { left_output } else { right_output };
                    if let Some(position) = position {
                        let sample = &input.samples[position];
                        selected = (side, sample.ordinal, sample.drop_name);
                        let value = OwnedValue::from_sample_with(
                            sample.value.as_ref(),
                            HistogramWork::new(run.account),
                        );
                        step.receive(crate::base::statistics::ValueParts::new(value, run.account));
                    } else {
                        step.activate(
                            side,
                            input.samples.iter().map(|sample| sample.ordinal),
                            run.account,
                        )?;
                    }
                }
                vector_matching::Action::Sample {
                    output: series,
                    labels,
                    hash,
                    parts,
                } => {
                    // A set chooses the current operand unchanged, including its name-removal mark.
                    let drop_name = if self.operator.is_set() {
                        selected.2
                    } else {
                        self.return_bool
                    };
                    let (key, copy, existing) = match &labels {
                        None => (hash, 0, series.map(|ordinal| ordinal as usize)),
                        Some(labels) => locate(
                            &self.output_index,
                            &self.output_labels,
                            self.copies.as_deref_mut(),
                            labels,
                            hash,
                            run.account,
                        ),
                    };
                    let next = self.output_labels.len();
                    *series = Some(existing.unwrap_or(next) as u32);
                    let ordinal = if let Some(ordinal) = existing {
                        // rangeEval fixes a set series' mark when its first point creates the series.
                        if !self.operator.is_set() {
                            if drop_name {
                                self.output_names.set_drop(ordinal);
                            }
                        }
                        ordinal
                    } else {
                        let labels = labels.expect("labels of a new series");
                        self.output_labels
                            .push(OwnedLabels::copy_from_checked(&labels, run.account));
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
                            next,
                            |prior| self.output_hashes[prior],
                            run.account,
                        );
                        next
                    };
                    let mut sample = TickSample::computed_value(ordinal, parts, time);
                    sample.drop_name = if self.operator.is_set() {
                        self.output_names.get(ordinal)
                    } else {
                        drop_name
                    };
                    output.samples.push(sample);
                }
                vector_matching::Action::Done(diagnostic) => {
                    if let Some(crate::functions::binary::value::Diagnostic::Annotation(kind)) =
                        diagnostic
                    {
                        run.notes.add(
                            kind,
                            b"",
                            run.compiled.expression.arena[node].span,
                            &run.compiled.expression.source,
                            run.account,
                        );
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
