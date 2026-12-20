// SPDX-License-Identifier: GPL-3.0-or-later
// Ordinal replay follows pinned promql/engine.go and quantile.go; see NOTICE.
use crate::{
    base::accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    base::shared::Strong,
    frontend::ast::{Expr, NodeId, ParsedExpression},
    functions::aggregate::FirstPresent,
    functions::binary::labels as binary_labels,
    model::annotations::AnnotationKind,
    model::result::OwnedValue,
    plan::evaluator::{EvaluatedSample, EvaluationError, EvaluationOptions},
    plan::evaluator_roster::{Descriptor, GroupDescriptor, PreparedGroupKey},
    storage::{Control, Interrupted},
    support::go_sort_program::{Operation, Program, physical_index},
    support::numerical::{floor, source_add, source_mul},
    support::position_index::PositionIndex,
};

const NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);

pub(crate) struct Plan {
    inputs: AccountedVec<Descriptor>,
    bindings: AccountedVec<usize>,
    index: PositionIndex,
}
impl Plan {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            inputs: AccountedVec::new(account, MemoryKind::Workspace),
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
        }
    }
    pub(crate) fn input_group(&self, ordinal: usize) -> usize {
        self.bindings[ordinal]
    }

    pub(crate) fn input_labels(
        &self,
        ordinal: usize,
    ) -> Option<&crate::model::result::OwnedLabels> {
        self.inputs.get(ordinal).map(|row| &row.labels)
    }

    fn append_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        groups: &mut AccountedVec<GroupDescriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let Expr::Aggregate {
            grouping, without, ..
        } = &expression.arena[node].expression
        else {
            unreachable!("typed quantile aggregate")
        };
        for row in rows {
            control.check()?;
            account.work(1);
            if !row.available() {
                self.inputs.push(row);
                self.bindings.push(usize::MAX);
                continue;
            }
            // The empty index cannot contain a hit, so its first key must be retained.
            let key = if groups.is_empty() {
                PreparedGroupKey::copied(
                    &row.labels,
                    grouping.as_deref(),
                    *without,
                    control,
                    account,
                )
            } else {
                PreparedGroupKey::new(&row.labels, grouping.as_deref(), *without, control, account)
            }?;
            let hash = key.hash();
            let position = if let Some(position) = self.index.find(
                hash,
                |position| Ok(groups[position].hash == hash),
                control,
                account,
            )? {
                position
            } else {
                let position = groups.len();
                groups.push(GroupDescriptor {
                    hash,
                    labels: key.into_owned(control, account)?,
                    whole_drop_name: None,
                });
                self.index.insert_new(
                    hash,
                    position,
                    |prior| Ok(groups[prior].hash),
                    control,
                    account,
                )?;
                position
            };
            self.inputs.push(row);
            self.bindings.push(position);
        }
        Ok(())
    }

    fn clear_prepared(&mut self, account: &QueryAccounting) {
        self.inputs = AccountedVec::new(account, MemoryKind::Workspace);
        self.bindings = AccountedVec::new(account, MemoryKind::Workspace);
        self.index = PositionIndex::new(account);
    }

    pub(crate) fn prepare_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<GroupDescriptor>, EvaluationError> {
        self.clear_prepared(account);
        let mut groups = AccountedVec::<GroupDescriptor>::new(account, MemoryKind::Workspace);
        let result = self.append_rows(rows, expression, node, &mut groups, control, account);
        if result.is_err() {
            self.clear_prepared(account);
        }
        result?;
        Ok(groups)
    }

    pub(crate) fn append_current_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        groups: &mut AccountedVec<GroupDescriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        self.append_rows(rows, expression, node, groups, control, account)
    }
}

struct Group {
    indices: AccountedVec<usize>,
    drop_name: bool,
}
struct Snapshot {
    _parameter_samples: Option<crate::base::statistics::OwnedSamples>,
    groups: AccountedVec<Group>,
    ignored: bool,
}
#[derive(Clone, Copy)]
enum Stage {
    Scan,
    Sort,
    Program,
    Emit,
    Done,
}
struct Comparison {
    inputs: [usize; 2],
    values: [f64; 2],
    position: usize,
    samples: [Option<crate::base::statistics::OwnedSamples>; 2],
}
enum Pending {
    Empty,
    Float(f64),
    Histogram,
}
pub(crate) enum Action<'a> {
    Continue,
    Child { ordinal: &'a usize },
    Sample(EvaluatedSample<'a>),
    Done(Option<AnnotationKind>),
}
pub(crate) struct Step<'a> {
    plan: &'a Plan,
    descriptors: &'a [GroupDescriptor],
    options: EvaluationOptions,
    stage: Stage,
    groups: AccountedVec<Group>,
    snapshot: Option<Strong<Snapshot>>,
    parameter: f64,
    input: usize,
    group: usize,
    waiting: bool,
    expected: Option<usize>,
    pending: Pending,
    pending_drop_name: bool,
    pending_samples: Option<crate::base::statistics::OwnedSamples>,
    parameter_samples: Option<crate::base::statistics::OwnedSamples>,
    program: Option<Program>,
    comparison: Option<Comparison>,
    reply: Option<bool>,
    weight: f64,
    ignored: bool,
    presence: Option<FirstPresent>,
}
impl<'a> Step<'a> {
    pub(crate) fn new_current(
        plan: &'a Plan,
        descriptors: &'a [GroupDescriptor],
        options: EvaluationOptions,
        parameter: f64,
        account: &QueryAccounting,
    ) -> Self {
        // The caller supplies this tick's already validated parameter and owns all current values.
        Self {
            plan,
            descriptors,
            options,
            stage: Stage::Scan,
            groups: AccountedVec::new(account, MemoryKind::Workspace),
            snapshot: None,
            parameter,
            input: 0,
            group: 0,
            waiting: false,
            expected: None,
            pending: Pending::Empty,
            pending_drop_name: false,
            pending_samples: None,
            parameter_samples: Some(crate::base::statistics::OwnedSamples::new(account, 1)),
            program: None,
            comparison: None,
            reply: None,
            weight: 0.0,
            ignored: false,
            presence: None,
        }
    }

    /// Publish groups in the order present inputs reach them, as a one-step evaluation must.
    pub(crate) fn follow_presence(&mut self, account: &QueryAccounting) {
        self.presence = Some(FirstPresent::new(account));
    }

    /// The group the Emit stage visits at position `self.group`. Reached groups come first; the
    /// positions after them stand for the unreached groups, which hold no input.
    fn emitted_group(&self) -> Option<usize> {
        match &self.presence {
            Some(presence) => presence.order().get(self.group).copied(),
            None => Some(self.group),
        }
    }

    fn request(&mut self, input: usize) -> Action<'a> {
        self.waiting = true;
        self.expected = Some(input);
        self.pending = Pending::Empty;
        self.pending_samples = None;
        Action::Child {
            ordinal: &self.plan.inputs[input].ordinal,
        }
    }
    pub(crate) fn receive(
        &mut self,
        sample: EvaluatedSample<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        control.check()?;
        account.work(1);
        if let Some(input) = self.expected {
            let row = &self.plan.inputs[input];
            if row.ordinal != sample.ordinal
                || !binary_labels::same(&row.labels, &sample.labels, control, account)?
            {
                return Ok(());
            }
        }
        if matches!(self.pending, Pending::Empty) {
            self.pending_drop_name = sample.drop_name;
            self.pending = match sample.value {
                OwnedValue::Float(value) => Pending::Float(value),
                OwnedValue::Histogram(_) => Pending::Histogram,
            };
            self.pending_samples = sample.float_samples;
        }
        Ok(())
    }
    fn float(&mut self) -> Result<f64, EvaluationError> {
        match std::mem::replace(&mut self.pending, Pending::Empty) {
            Pending::Float(value) => Ok(value),
            _ => Err(EvaluationError::Invalid(
                "quantile operand changed during replay",
            )),
        }
    }
    fn publish(&mut self, control: &Control, account: &QueryAccounting) -> Result<(), Interrupted> {
        control.check()?;
        let groups = std::mem::replace(
            &mut self.groups,
            AccountedVec::new(account, MemoryKind::Workspace),
        );
        let snapshot = Strong::new_in(
            Snapshot {
                _parameter_samples: self
                    .parameter_samples
                    .as_ref()
                    .map(|_| crate::base::statistics::OwnedSamples::new(account, 1)),
                groups,
                ignored: self.ignored,
            },
            Some(&AllocationContext::new(account, MemoryKind::Workspace)),
        );
        self.snapshot = Some(snapshot);
        self.group = 0;
        self.stage = Stage::Emit;
        Ok(())
    }
    fn emit(
        &mut self,
        value: f64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        let ordinal = self.emitted_group().expect("emitted quantile group");
        self.group += 1;
        let descriptor = &self.descriptors[ordinal];
        let step_flag =
            self.snapshot.as_ref().expect("quantile snapshot").groups[ordinal].drop_name;
        let labels = crate::model::sample_labels::SampleLabels::aggregate(
            &descriptor.labels,
            account,
            control,
        )?;
        Ok(Action::Sample(EvaluatedSample {
            ordinal,
            labels,
            float_samples: Some(crate::base::statistics::OwnedSamples::new(account, 1)),
            value: OwnedValue::Float(value),
            source_time_ms: self.options.time_ms,
            source_start_time_ms: 0,
            // Discovery-time snapshots precede final whole-matrix flag preparation.
            drop_name: descriptor.whole_drop_name.unwrap_or(step_flag),
        }))
    }
    pub(crate) fn advance(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        let count = self.plan.inputs.len();
        self.advance_in_order(count, |position| position, control, account)
    }

    /// Scan `count` inputs in the order `ordinal` gives them (an input vector's order).
    pub(crate) fn advance_in_order(
        &mut self,
        count: usize,
        ordinal: impl Fn(usize) -> usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        control.check()?;
        account.work(1);
        match self.stage {
            Stage::Scan => {
                if self.groups.is_empty() {
                    for _ in self.descriptors {
                        control.check()?;
                        account.work(1);
                        self.groups.push(Group {
                            indices: AccountedVec::new(account, MemoryKind::Workspace),
                            drop_name: false,
                        });
                    }
                }
                if self.input == count {
                    self.stage = Stage::Sort;
                    return Ok(Action::Continue);
                }
                let candidate = ordinal(self.input);
                if !self.plan.inputs[candidate].available() {
                    self.input += 1;
                    return Ok(Action::Continue);
                }
                if !self.waiting {
                    return Ok(self.request(candidate));
                }
                self.waiting = false;
                let binding = self.plan.bindings[candidate];
                let group = &mut self.groups[binding];
                let _pending_samples = self.pending_samples.take();
                match std::mem::replace(&mut self.pending, Pending::Empty) {
                    Pending::Empty => (),
                    value => {
                        if let Some(presence) = &mut self.presence {
                            presence.reach(binding);
                        }
                        let flag = self.pending_drop_name;
                        if group.indices.is_empty() {
                            group.drop_name = flag;
                        } else {
                            group.drop_name |= flag;
                        }
                        match value {
                            Pending::Float(_) => group.indices.push(candidate),
                            Pending::Histogram => self.ignored = true,
                            Pending::Empty => unreachable!(),
                        }
                    }
                }
                self.input += 1;
            }
            Stage::Sort => {
                // Invalid q still consumes every body head, flag and ignored histogram first.
                if self.parameter.is_nan()
                    || !(0.0..=1.0).contains(&self.parameter)
                    || self.group == self.groups.len()
                {
                    self.publish(control, account)?;
                } else if self.groups[self.group].indices.len() > 1 {
                    self.program =
                        Some(Program::sort(self.groups[self.group].indices.len() as u64));
                    self.stage = Stage::Program;
                } else {
                    self.group += 1;
                }
            }
            Stage::Program => {
                if self.comparison.is_some() {
                    if self.waiting {
                        self.waiting = false;
                        let value = self.float()?;
                        let comparison = self.comparison.as_mut().expect("quantile comparison");
                        comparison.values[comparison.position] = value;
                        comparison.samples[comparison.position] = self.pending_samples.take();
                        comparison.position += 1;
                    }
                    let comparison = self.comparison.as_ref().expect("quantile comparison");
                    if comparison.position < 2 {
                        return Ok(self.request(comparison.inputs[comparison.position]));
                    }
                    let [left, right] = comparison.values;
                    self.reply = Some(left.is_nan() || left < right);
                    self.comparison = None;
                    return Ok(Action::Continue);
                }
                match self
                    .program
                    .as_mut()
                    .expect("quantile sort program")
                    .next(self.reply.take())
                {
                    Operation::Step => (),
                    Operation::Swap(left, right) => {
                        let indices = &mut self.groups[self.group].indices;
                        let (left, right) = (
                            physical_index(left, indices.len()),
                            physical_index(right, indices.len()),
                        );
                        indices.swap(left, right);
                    }
                    Operation::Less(left, right) => {
                        let indices = &self.groups[self.group].indices;
                        let (left, right) = (
                            physical_index(left, indices.len()),
                            physical_index(right, indices.len()),
                        );
                        self.comparison = Some(Comparison {
                            inputs: [indices[left], indices[right]],
                            values: [0.0; 2],
                            samples: [None, None],
                            position: 0,
                        });
                    }
                    Operation::Done => {
                        self.program = None;
                        self.group += 1;
                        self.stage = Stage::Sort;
                    }
                }
            }
            Stage::Emit => {
                let snapshot = self.snapshot.as_ref().expect("quantile snapshot");
                if self.group >= snapshot.groups.len() {
                    self.stage = Stage::Done;
                    return Ok(Action::Continue);
                }
                let Some(group) = self.emitted_group().map(|group| &snapshot.groups[group]) else {
                    // One visit per group keeps the work of the scan in group order.
                    self.group += 1;
                    return Ok(Action::Continue);
                };
                if group.indices.is_empty() {
                    self.group += 1;
                    return Ok(Action::Continue);
                }
                if self.parameter.is_nan() {
                    return self.emit(NAN, control, account);
                }
                if self.parameter < 0.0 {
                    return self.emit(f64::NEG_INFINITY, control, account);
                }
                if self.parameter > 1.0 {
                    return self.emit(f64::INFINITY, control, account);
                }
                if self.comparison.is_none() {
                    let last = (group.indices.len() - 1) as f64;
                    let rank = self.parameter * last;
                    let lower = floor(rank).max(0.0);
                    let upper = (lower + 1.0).min(last);
                    self.weight = rank - floor(rank);
                    self.comparison = Some(Comparison {
                        inputs: [group.indices[lower as usize], group.indices[upper as usize]],
                        values: [0.0; 2],
                        samples: [None, None],
                        position: 0,
                    });
                }
                if self.waiting {
                    self.waiting = false;
                    let value = self.float()?;
                    let comparison = self.comparison.as_mut().expect("quantile endpoints");
                    comparison.values[comparison.position] = value;
                    comparison.samples[comparison.position] = self.pending_samples.take();
                    comparison.position += 1;
                }
                let comparison = self.comparison.as_ref().expect("quantile endpoints");
                if comparison.position < 2 {
                    return Ok(self.request(comparison.inputs[comparison.position]));
                }
                let [lower, upper] = self.comparison.take().expect("quantile endpoints").values;
                let lower_product = source_mul(1.0 - self.weight, lower);
                let upper_product = source_mul(upper, self.weight);
                return self.emit(source_add(upper_product, lower_product), control, account);
            }
            Stage::Done => {
                let ignored = self
                    .snapshot
                    .as_ref()
                    .map_or(self.ignored, |snapshot| snapshot.ignored);
                return Ok(Action::Done(ignored.then_some(
                    AnnotationKind::HistogramIgnoredInAggregation(
                        crate::frontend::token::TokenKind::QUANTILE,
                    ),
                )));
            }
        }
        Ok(Action::Continue)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::test_storage::group_preparation as fixture;
    use crate::{
        base::accounting::EngineAccounting, model::result::OwnedLabels,
        model::sample_labels::SampleLabels, storage::LabelRef, support::label_hash,
    };

    #[test]
    fn preparation_preserves_full_groups_before_first_key_allocation_guard() {
        let mut costs = Vec::new();
        for count in [1, 32] {
            for unique in [false, true] {
                for fields in [4, 63, 64, 65, 128] {
                    for without in [false, true] {
                        for width in [16, 4096] {
                            let engine = EngineAccounting::default();
                            let account = engine.query();
                            let control = Control::default();
                            let expression = fixture::expression(
                                &fixture::query("quantile", fields, without),
                                &account,
                                &control,
                            );
                            let rows = fixture::population(
                                count, width, fields, unique, &account, &control,
                            );
                            let expected = fixture::identities(&rows);
                            let expected_labels: Vec<_> = rows
                                .iter()
                                .map(|row| vec![(b"job".to_vec(), row.labels.0[2].value.to_vec())])
                                .collect();
                            let mut plan = Plan::new(&account);
                            let before = account.snapshot();
                            let groups = plan
                                .prepare_rows(
                                    rows,
                                    &expression,
                                    expression.root,
                                    &control,
                                    &account,
                                )
                                .unwrap();
                            let after = account.snapshot();
                            assert_eq!(fixture::identities(&plan.inputs), expected);
                            assert_eq!(groups.len(), if unique { count } else { 1 });
                            assert_eq!(
                                &*plan.bindings,
                                (0..count)
                                    .map(|position| if unique { position } else { 0 })
                                    .collect::<Vec<_>>()
                            );
                            for (position, group) in groups.iter().enumerate() {
                                assert_eq!(fixture::raw(&group.labels), expected_labels[position]);
                                assert_eq!(
                                    group.hash,
                                    label_hash::grouping(&group.labels, &control, &account)
                                        .unwrap()
                                );
                                assert_eq!(group.whole_drop_name, None);
                            }
                            let acquired = after.memory[MemoryKind::Workspace as usize].acquired
                                - before.memory[MemoryKind::Workspace as usize].acquired;
                            assert!(after.memory.iter().all(|memory| !memory.overflowed));
                            costs.push((count, unique, fields, without, width, acquired));
                            eprintln!(
                                "quantile-preparation count={count} unique={unique} fields={fields} without={without} width={width} acquired={acquired}"
                            );
                            drop((groups, plan, expression));
                            account.snapshot().assert_memory_released();
                            drop(account);
                            engine.snapshot().assert_memory_released();
                        }
                    }
                }
            }
        }
        assert_eq!(costs.len(), 80);
        eprintln!("complete quantile-preparation constructor controls:80");
        for pair in costs.chunks_exact(2) {
            let (count, unique, fields, _, _, _) = pair[0];
            let copied = if unique || fields > 64 { count } else { 1 };
            assert_eq!(
                pair[1].5 - pair[0].5,
                (copied * (4096 - 16)) as u64,
                "selected-value acquisition must follow surviving first keys or original large-field fallback: {:?}",
                pair
            );
        }
    }

    #[test]
    fn preparation_preserves_first_raw_keys_and_position_bindings() {
        for case in 0..6 {
            for reverse in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let (rows, expected_groups, bindings, grouping) =
                    fixture::raw_case(case, reverse, &account, &control);
                let expected = fixture::identities(&rows);
                let expression =
                    fixture::expression(&format!("quantile {grouping}(0.5,m)"), &account, &control);
                let mut plan = Plan::new(&account);
                let groups = plan
                    .prepare_rows(rows, &expression, expression.root, &control, &account)
                    .unwrap();
                assert_eq!(fixture::identities(&plan.inputs), expected);
                assert_eq!(&*plan.bindings, bindings);
                assert_eq!(groups.len(), expected_groups.len());
                for (group, (hash, labels)) in groups.iter().zip(expected_groups) {
                    assert_eq!(group.hash, hash);
                    assert_eq!(fixture::raw(&group.labels), labels);
                    assert_eq!(group.whole_drop_name, None);
                }
                drop((groups, plan, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn preparation_interruptions_release_consumed_rows_and_partial_first_keys() {
        for fields in [4, 65] {
            for boundary in 0..4 {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let expression = fixture::expression(
                    &fixture::query("quantile", fields, false),
                    &account,
                    &control,
                );
                let mut plan = Plan::new(&account);
                let inputless = account.snapshot().memory[MemoryKind::Workspace as usize].current;
                let mut raw: Vec<_> = {
                    let rows = fixture::population(2, 65_536, fields, true, &account, &control);
                    rows.iter().map(|row| fixture::raw(&row.labels)).collect()
                };
                raw[0]
                    .iter_mut()
                    .find(|(name, _)| name == b"job")
                    .unwrap()
                    .1 = b"first".to_vec();
                let prefix_rows = fixture::rows(vec![raw[0].clone()], &account, &control);
                let mut prefix = Plan::new(&account);
                let start = account.snapshot();
                let prefix_groups = prefix
                    .prepare_rows(
                        prefix_rows,
                        &expression,
                        expression.root,
                        &control,
                        &account,
                    )
                    .unwrap();
                let prefix_work = account.snapshot().work - start.work;
                let prefix_acquired = account.snapshot().memory[MemoryKind::Workspace as usize]
                    .acquired
                    - start.memory[MemoryKind::Workspace as usize].acquired;
                drop((prefix_groups, prefix));
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    inputless
                );
                let rows = fixture::rows(raw, &account, &control);
                let Expr::Aggregate {
                    grouping, without, ..
                } = &expression.arena[expression.root].expression
                else {
                    unreachable!()
                };
                let start = account.snapshot().work;
                crate::plan::evaluator_roster::group_hash(
                    &rows[1].labels,
                    grouping.as_deref(),
                    *without,
                    &control,
                    &account,
                )
                .unwrap();
                let hash_work = account.snapshot().work - start;
                let copy_work = if fields > 64 {
                    let start = account.snapshot().work;
                    let copied = crate::plan::evaluator_roster::copy_group_key(
                        &rows[1].labels,
                        grouping.as_deref(),
                        *without,
                        &control,
                        &account,
                    )
                    .unwrap();
                    let work = account.snapshot().work - start;
                    drop(copied);
                    work
                } else {
                    0
                };
                let before = account.snapshot();
                let budget = match boundary {
                    0 => 1,
                    1 => prefix_work + 1 + 8192,
                    2 if fields <= 64 => prefix_work + 1 + hash_work,
                    2 => prefix_work + 1 + copy_work,
                    _ if fields <= 64 => prefix_work + 1 + hash_work + 1 + 8192,
                    _ => prefix_work + 1 + 16384,
                };
                let result = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    budget,
                    || plan.prepare_rows(rows, &expression, expression.root, &control, &account),
                );
                assert!(matches!(
                    result,
                    Err(EvaluationError::Interrupted(Interrupted::Cancelled))
                ));
                assert!(plan.inputs.is_empty() && plan.bindings.is_empty());
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    inputless
                );
                if fields <= 64 && boundary <= 2 {
                    assert_eq!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].acquired
                            - before.memory[MemoryKind::Workspace as usize].acquired,
                        if boundary == 0 { 0 } else { prefix_acquired }
                    );
                } else if boundary != 0 {
                    assert!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].acquired
                            - before.memory[MemoryKind::Workspace as usize].acquired
                            > prefix_acquired
                    );
                } else {
                    assert_eq!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].acquired,
                        before.memory[MemoryKind::Workspace as usize].acquired
                    );
                }
                drop((plan, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn preparation_preserves_empty_and_only_bit63_keys_across_fallback() {
        for count in [0, 1, 2] {
            for fields in [0, 1, 63, 64, 65, 128] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let expression = fixture::expression("quantile by(job)(NaN,m)", &account, &control);
                let raw: fixture::RawLabels = (0..fields)
                    .map(|position| {
                        if position == 63 {
                            (b"job".to_vec(), vec![])
                        } else {
                            (format!("f{position:03}").into_bytes(), vec![b'x'])
                        }
                    })
                    .collect();
                let mut raw = vec![raw; count];
                if count == 2 && fields >= 64 {
                    raw[0][63].1 = b"first".to_vec();
                }
                let rows = fixture::rows(raw, &account, &control);
                let expected = fixture::identities(&rows);
                let mut plan = Plan::new(&account);
                let groups = plan
                    .prepare_rows(rows, &expression, expression.root, &control, &account)
                    .unwrap();
                assert_eq!(fixture::identities(&plan.inputs), expected);
                assert_eq!(plan.bindings.len(), count);
                let distinct = count == 2 && fields >= 64;
                assert_eq!(
                    groups.len(),
                    usize::from(count != 0) + usize::from(distinct)
                );
                if count != 0 {
                    assert_eq!(plan.bindings[0], 0);
                    if count == 2 {
                        assert_eq!(plan.bindings[1], usize::from(distinct));
                    }
                    assert_eq!(
                        fixture::raw(&groups[0].labels),
                        if fields >= 64 {
                            vec![(
                                b"job".to_vec(),
                                if distinct { b"first".to_vec() } else { vec![] },
                            )]
                        } else {
                            vec![]
                        }
                    );
                    if distinct {
                        assert_eq!(
                            fixture::raw(&groups[1].labels),
                            vec![(b"job".to_vec(), vec![])]
                        );
                    }
                }
                for group in &*groups {
                    assert_eq!(
                        group.hash,
                        label_hash::grouping(&group.labels, &control, &account).unwrap()
                    );
                }
                drop((groups, plan, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let expression = fixture::expression("quantile by()(NaN,m)", &account, &control);
        let mut plan = Plan::new(&account);
        control.cancellation.cancel();
        let groups = plan
            .prepare_rows(
                AccountedVec::new(&account, MemoryKind::Workspace),
                &expression,
                expression.root,
                &control,
                &account,
            )
            .unwrap();
        assert!(groups.is_empty() && plan.inputs.is_empty() && plan.bindings.is_empty());
        drop((groups, plan, expression));
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    fn published<'a>(
        plan: &'a Plan,
        descriptors: &'a [GroupDescriptor],
        drop_name: bool,
        account: &QueryAccounting,
    ) -> Step<'a> {
        let mut step = Step::new_current(
            plan,
            descriptors,
            EvaluationOptions {
                time_ms: 3000,
                start_ms: 1000,
                end_ms: 3000,
                step_ms: 1000,
                lookback_ms: 1,
                start_timestamps: false,
                delayed_name_removal: false,
            },
            -1.0,
            account,
        );
        let mut indices = AccountedVec::new(account, MemoryKind::Workspace);
        indices.push(0);
        step.groups.push(Group { indices, drop_name });
        step.publish(&Control::default(), account).unwrap();
        step
    }

    #[test]
    fn quantile_emission_borrows_group_descriptor_labels_and_materializes_retained_labels() {
        for shape in 0..3 {
            for whole_drop_name in [None, Some(false), Some(true)] {
                for drop_name in [false, true] {
                    let account = EngineAccounting::default().query();
                    let control = Control::default();
                    let bytes = vec![0xff; 65_536];
                    let mut refs = vec![
                        LabelRef {
                            name: b"__name__",
                            value: b"m",
                        },
                        LabelRef {
                            name: b"id",
                            value: &bytes,
                        },
                    ];
                    if shape == 1 {
                        refs.insert(
                            1,
                            LabelRef {
                                name: b"empty",
                                value: b"",
                            },
                        );
                    } else if shape == 2 {
                        refs.clear();
                    }
                    let descriptors = [GroupDescriptor {
                        hash: 0,
                        labels: OwnedLabels::copy_from(&refs, &account, MemoryKind::Workspace),
                        whole_drop_name,
                    }];
                    let plan = Plan::new(&account);
                    let mut step = published(&plan, &descriptors, drop_name, &account);
                    let before = account.snapshot().memory;
                    let Action::Sample(sample) = step.advance(&control, &account).unwrap() else {
                        panic!("published quantile group must emit");
                    };
                    assert_eq!(sample.ordinal, 0);
                    assert_eq!(sample.source_time_ms, 3000);
                    assert_eq!(sample.source_start_time_ms, 0);
                    assert_eq!(sample.drop_name, whole_drop_name.unwrap_or(drop_name));
                    let OwnedValue::Float(value) = sample.value else {
                        panic!("quantile emits a float");
                    };
                    assert_eq!(value.to_bits(), f64::NEG_INFINITY.to_bits());
                    if shape == 1 {
                        assert!(matches!(sample.labels, SampleLabels::Owned(_)));
                        assert_eq!(sample.labels.0.len(), 2);
                        assert_eq!(descriptors[0].labels.0.len(), 3);
                        assert!(descriptors[0].labels.0[1].value.is_empty());
                    } else {
                        assert!(matches!(sample.labels, SampleLabels::Borrowed(labels)
                            if std::ptr::eq(labels, &descriptors[0].labels)));
                        assert_eq!(account.snapshot().memory, before);
                    }
                    let retained = sample.labels.into_owned(&account, &control).unwrap();
                    drop(sample.float_samples);
                    let mut replay = published(&plan, &descriptors, drop_name, &account);
                    let Action::Sample(mut sample) = replay.advance(&control, &account).unwrap()
                    else {
                        panic!("published quantile group must emit again");
                    };
                    sample
                        .labels
                        .make_owned(&account, &control)
                        .unwrap()
                        .set(b"id", b"changed", &account, MemoryKind::Workspace, &control)
                        .unwrap();
                    assert_eq!(descriptors[0].labels.0.len(), refs.len());
                    if shape != 2 {
                        assert_eq!(
                            descriptors[0].labels.0.last().unwrap().value.as_ref(),
                            &bytes
                        );
                        assert_eq!(retained.0.last().unwrap().value.as_ref(), &bytes);
                    }
                    drop((sample, replay, step));
                    drop((plan, descriptors));
                    assert_eq!(retained.0.len(), if shape == 2 { 0 } else { 2 });
                    drop(retained);
                    account.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn quantile_emission_controls_cover_complete_label_walks_and_release() {
        for empty in [false, true] {
            let account = EngineAccounting::default().query();
            let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
            for index in 0..10_000 {
                labels.push(
                    format!("label_{index:05}").as_bytes(),
                    if empty && index == 9999 {
                        b""
                    } else {
                        b"value"
                    },
                    &account,
                    MemoryKind::Workspace,
                );
            }
            let descriptors = [GroupDescriptor {
                hash: 0,
                labels,
                whole_drop_name: None,
            }];
            let plan = Plan::new(&account);
            let mut step = published(&plan, &descriptors, false, &account);
            let before = account.snapshot().work;
            let sample = step.advance(&Control::default(), &account).unwrap();
            let work = account.snapshot().work - before;
            assert!(work > 8192);
            drop((sample, step));
            for budget in [0, 1, 8192, work] {
                let mut step = published(&plan, &descriptors, false, &account);
                let control = Control::default();
                if budget == 0 {
                    control.cancellation.cancel();
                }
                let before = account.snapshot().memory;
                let result = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    budget,
                    || step.advance(&control, &account),
                );
                assert!(matches!(
                    result,
                    Err(EvaluationError::Interrupted(Interrupted::Cancelled))
                ));
                assert!(
                    account
                        .snapshot()
                        .memory
                        .iter()
                        .zip(before)
                        .all(|(now, old)| now.current == old.current)
                );
            }
            drop((plan, descriptors));
            account.snapshot().assert_memory_released();
        }
    }
}
