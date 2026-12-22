// SPDX-License-Identifier: GPL-3.0-or-later
//! Current-tick adapters for value-dependent aggregate kernels.
use super::graph::{TickSample, TickVector, scope_end, scope_start};
use super::*;
use crate::{
    model::result::{OwnedLabels, OwnedValue},
    storage::LabelRef,
};

#[derive(Clone, Copy)]
pub(super) enum Operator {
    Selection(TokenKind),
    Quantile,
    CountValues,
}

pub(super) struct Spec {
    operator: Operator,
    pub(super) parameter: NodeId,
    literal: Option<f64>,
    pub(super) operand: Option<scalar::OperandPlan>,
    count: Option<crate::functions::aggregate::count_values::Plan>,
}

impl Spec {
    pub(super) fn bind_count(
        &mut self,
        root: NodeId,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if self.dynamic() && self.count.is_none() {
            self.count = Some(crate::functions::aggregate::count_values::Plan::prepare(
                &query.expression,
                root,
                prepared,
                control,
                account,
            )?);
        }
        Ok(())
    }

    pub(super) fn dynamic(&self) -> bool {
        matches!(self.operator, Operator::CountValues)
    }

    pub(super) fn prepare(
        root: NodeId,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        let Expr::Aggregate {
            operator,
            parameter: Some(parameter),
            ..
        } = &query.expression.arena[root].expression
        else {
            return Ok(None);
        };
        let operator = match operator {
            TokenKind::TOPK | TokenKind::BOTTOMK | TokenKind::LIMITK | TokenKind::LIMIT_RATIO => {
                Operator::Selection(*operator)
            }
            TokenKind::QUANTILE => Operator::Quantile,
            TokenKind::COUNT_VALUES => {
                return Ok(Some(Self {
                    operator: Operator::CountValues,
                    parameter: *parameter,
                    literal: None,
                    operand: None,
                    count: None,
                }));
            }
            _ => return Ok(None),
        };
        let parameter =
            prepared
                .preprocessing
                .child(&query.expression, root, *parameter, control, account)?;
        let literal = scalar::parameter(query, prepared, parameter, control, account)?;
        let operand = if literal.is_some() {
            None
        } else {
            scalar::graph_operand(query, prepared, parameter, control, account)?
        };
        if literal.is_none() && operand.is_none() {
            return Err(EvaluationError::Unsupported(
                "streaming evaluator does not cover this expression",
            )
            .into());
        }
        Ok(Some(Self {
            operator,
            parameter,
            literal,
            operand,
            count: None,
        }))
    }
}

enum Kind {
    Selection(crate::functions::aggregate::topk::Plan),
    Quantile {
        plan: crate::functions::aggregate::quantile_aggregate::Plan,
        descriptors: AccountedVec<crate::plan::descriptors::GroupDescriptor>,
    },
    CountValues {
        plan: crate::functions::aggregate::count_values::Plan,
        cache: std::cell::RefCell<crate::functions::aggregate::count_values::Cache>,
        inputs: AccountedVec<OwnedLabels>,
    },
}

pub(super) struct State {
    kind: Kind,
    operator: Operator,
    parameter_node: NodeId,
    parameter: Option<f64>,
    summary: crate::functions::aggregate::topk::Parameters,
    summarized_literal: bool,
    positions: AccountedVec<usize>,
    pub(super) output: Option<TickVector>,
    fixed: bool,
    // Go's evaluator for this node has one timestamp: groups follow the present inputs.
    one_step: bool,
    pub(super) first: super::graph::FirstMembers,
    fixed_complete: bool,
}

impl State {
    pub(super) fn quantile_group(&self, ordinal: usize) -> usize {
        let Kind::Quantile { plan, .. } = &self.kind else {
            unreachable!("quantile group")
        };
        plan.input_group(ordinal)
    }

    pub(super) fn ordered_input<'a>(
        &'a self,
        input: &'a TickVector,
    ) -> impl Iterator<Item = &'a TickSample> {
        self.positions
            .iter()
            .filter_map(|&position| input.samples.get(position))
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn new(
        spec: Spec,
        rows: AccountedVec<crate::plan::descriptors::Descriptor>,
        fixed: bool,
        one_step: bool,
        first: super::graph::FirstMembers,
        control: &Control,
        account: &QueryAccounting,
        expression: &ParsedExpression,
        node: NodeId,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut positions = AccountedVec::with_capacity_in(rows.len(), Some(&workspace));
        for _ in 0..rows.len() {
            positions.push(usize::MAX);
        }
        let count = rows.len();
        let kind = match spec.operator {
            Operator::Selection(operator) => {
                let mut plan = crate::functions::aggregate::topk::Plan::new(operator, account);
                plan.prepare_current_rows(rows, expression, node, control, account)?;
                Kind::Selection(plan)
            }
            Operator::Quantile => {
                let mut plan = crate::functions::aggregate::quantile_aggregate::Plan::new(account);
                let mut descriptors =
                    plan.prepare_rows(rows, expression, node, control, account)?;
                // Raw empty values participate in grouping, but not in the published labelset.
                for descriptor in &mut *descriptors {
                    descriptor.labels.reset_checked(account, control)?;
                }
                Kind::Quantile { plan, descriptors }
            }
            Operator::CountValues => {
                let mut inputs = AccountedVec::with_capacity_in(rows.len(), Some(&workspace));
                for row in rows {
                    inputs.push(row.labels);
                }
                Kind::CountValues {
                    plan: spec.count.expect("prepared count_values"),
                    cache: std::cell::RefCell::new(
                        crate::functions::aggregate::count_values::Cache::new(account),
                    ),
                    inputs,
                }
            }
        };
        let mut summary =
            crate::functions::aggregate::topk::Parameters::new(spec.literal.is_some());
        if let Some(value) = spec.literal {
            summary.push(value, account);
        }
        Ok(Self {
            kind,
            operator: spec.operator,
            parameter_node: spec.parameter,
            parameter: spec.literal,
            summary,
            summarized_literal: spec.literal.is_some(),
            positions,
            output: Some(TickVector::with_capacity(0, count, account)),
            fixed,
            one_step,
            first,
            fixed_complete: false,
        })
    }

    pub(super) fn rebind(
        &mut self,
        rows: AccountedVec<crate::plan::descriptors::Descriptor>,
        control: &Control,
        account: &QueryAccounting,
        expression: &ParsedExpression,
        node: NodeId,
    ) -> Result<(), ExecutionError> {
        self.positions
            .resize(self.positions.len() + rows.len(), usize::MAX);
        match &mut self.kind {
            Kind::Selection(plan) => {
                plan.append_current_rows(rows, expression, node, control, account)?;
            }
            Kind::Quantile { plan, descriptors } => {
                let first = descriptors.len();
                plan.append_current_rows(rows, expression, node, descriptors, control, account)?;
                // Existing descriptors are already normalized; new groups still use raw keys.
                for descriptor in &mut descriptors[first..] {
                    descriptor.labels.reset_checked(account, control)?;
                }
            }
            Kind::CountValues { inputs, .. } => {
                for row in rows {
                    inputs.push(row.labels);
                }
            }
        }
        self.fixed_complete = false;
        Ok(())
    }

    pub(super) fn set_parameter(
        &mut self,
        value: f64,
        _control: &Control,
        account: &QueryAccounting,
    ) {
        self.parameter = Some(value);
        if !self.summarized_literal {
            self.summary.push(value, account);
        }
    }

    pub(super) fn cardinality(&self) -> usize {
        match &self.kind {
            Kind::Selection(plan) => plan.input_count(),
            Kind::Quantile { descriptors, .. } => descriptors.len(),
            Kind::CountValues { cache, .. } => cache.borrow().binding_count(),
        }
    }

    pub(super) fn forwards_ordinals(&self) -> bool {
        matches!(self.kind, Kind::Selection(_))
    }

    pub(super) fn labels(
        &mut self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        let labels = match &mut self.kind {
            Kind::Selection(plan) => plan.input_labels(ordinal),
            Kind::Quantile { descriptors, .. } => descriptors.get(ordinal).map(|row| &row.labels),
            Kind::CountValues { cache, .. } => {
                let labels = cache
                    .get_mut()
                    .binding_labels(ordinal)
                    .expect("emitted count_values binding");
                return labels.views_checked(account, control).map_err(Into::into);
            }
        }
        .expect("rule label ordinal");
        labels.views_checked(account, control).map_err(Into::into)
    }

    fn options(&self, time: i64, run: &FoldRun<'_>) -> crate::plan::rules::EvaluationOptions {
        crate::plan::rules::EvaluationOptions {
            time_ms: time,
            start_ms: scope_start(run),
            end_ms: scope_end(run),
            step_ms: run.plan.schedule.step_ms,
            lookback_ms: run.compiled.options.lookback_ms,
            delayed_name_removal: run.compiled.options.delayed_name_removal,
        }
    }

    fn feed<'a>(
        positions: &[usize],
        input: &TickVector,
        ordinal: &usize,
        labels: impl Fn(usize) -> Result<&'a OwnedLabels, ExecutionError>,
        mut receive: impl FnMut(crate::plan::rules::EvaluatedSample<'a>) -> Result<(), ExecutionError>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let feed_one = |position: usize,
                        receive: &mut dyn FnMut(
            crate::plan::rules::EvaluatedSample<'a>,
        ) -> Result<(), ExecutionError>|
         -> Result<(), ExecutionError> {
            let sample = &input.samples[position];
            let value = OwnedValue::from_sample_checked(
                sample.value.as_ref(),
                control,
                account,
                MemoryKind::Workspace,
            )?;
            receive(crate::plan::rules::EvaluatedSample {
                ordinal: sample.ordinal,
                labels: crate::model::sample_labels::SampleLabels::Borrowed(labels(
                    sample.ordinal,
                )?),
                float_samples: crate::base::statistics::hold_float(account, value.as_ref()),
                value,
                source_time_ms: sample.source_time_ms,
                source_start_time_ms: sample.value.start_ms(),
                drop_name: sample.drop_name,
            })
        };
        let position = positions[*ordinal];
        if position != usize::MAX {
            feed_one(position, &mut receive)?;
        }
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        node: NodeId,
        input: Option<&TickVector>,
        key: impl Fn(usize) -> usize,
        time: i64,
        run: &mut FoldRun<'_>,
    ) -> Result<&mut TickVector, ExecutionError> {
        if self.fixed && self.fixed_complete {
            let output = self.output.as_mut().expect("rule output");
            output.set_computed_time(time);
            return Ok(output);
        }
        let control = run.control;
        let account = run.account;
        if let Operator::Selection(operator) = self.operator
            && !crate::functions::aggregate::topk::Parameters::productive_tick(
                operator,
                self.parameter.expect("evaluated selection parameter"),
            )
        {
            // Go validates the whole parameter series after the vector argument.
            if self.fixed || run.plan.first == run.plan.last {
                self.summary.validate(operator, control, account)?;
            }
            let output = self.output.as_mut().expect("rule output");
            output.samples.clear();
            output.set_computed_time(time);
            self.fixed_complete = self.fixed;
            return Ok(output);
        }
        self.positions.fill(usize::MAX);
        if let Some(input) = input {
            for (position, sample) in input.samples.iter().enumerate() {
                self.positions[sample.ordinal] = position;
                if let Kind::Quantile { plan, .. } = &self.kind {
                    let group = plan.input_group(sample.ordinal);
                    self.first
                        .reach(group, sample.ordinal, || key(sample.ordinal));
                }
            }
        }
        self.first.settle(&key, control)?;
        let options = self.options(time, run);
        let parameter = self.parameter.unwrap_or(0.0);
        let output = self.output.as_mut().expect("rule output");
        output.samples.clear();
        match &mut self.kind {
            Kind::Selection(plan) => {
                let mut step = crate::functions::aggregate::topk::Step::new_current(
                    plan, options, parameter, account,
                );
                if self.one_step {
                    step.follow_presence(account);
                }
                loop {
                    let action = if let Some(vector) = input {
                        step.advance_in_order(
                            vector.samples.len(),
                            |index| vector.samples[index].ordinal,
                            control,
                            account,
                        )?
                    } else {
                        step.advance(control, account)?
                    };
                    match action {
                        crate::functions::aggregate::topk::Action::Continue => {}
                        crate::functions::aggregate::topk::Action::Child { ordinal } => {
                            if let Some(input) = input {
                                Self::feed(
                                    &self.positions,
                                    input,
                                    ordinal,
                                    |ordinal| {
                                        plan.input_labels(ordinal).ok_or_else(|| {
                                            EvaluationError::Invalid("selection input is missing")
                                                .into()
                                        })
                                    },
                                    |sample| {
                                        step.receive(sample, control, account)?;
                                        Ok(())
                                    },
                                    control,
                                    account,
                                )?;
                            }
                        }
                        crate::functions::aggregate::topk::Action::Sample(sample) => {
                            output.samples.push(TickSample::computed(sample));
                        }
                        crate::functions::aggregate::topk::Action::Done(annotation) => {
                            if let Some(kind) = annotation {
                                run.notes.add(
                                    kind,
                                    b"",
                                    run.compiled.expression.arena[node].span,
                                    &run.compiled.expression.source,
                                    control,
                                    account,
                                )?;
                            }
                            break;
                        }
                    }
                }
            }
            Kind::Quantile { plan, descriptors } => {
                let mut step = crate::functions::aggregate::quantile_aggregate::Step::new_current(
                    plan,
                    descriptors,
                    options,
                    parameter,
                    account,
                );
                if self.one_step {
                    step.follow_presence(account);
                }
                loop {
                    let action = match input {
                        Some(vector) if self.one_step => step.advance_in_order(
                            vector.samples.len(),
                            |index| vector.samples[index].ordinal,
                            control,
                            account,
                        )?,
                        _ => step.advance(control, account)?,
                    };
                    match action {
                        crate::functions::aggregate::quantile_aggregate::Action::Continue => {}
                        crate::functions::aggregate::quantile_aggregate::Action::Child {
                            ordinal,
                        } => {
                            if let Some(input) = input {
                                Self::feed(
                                    &self.positions,
                                    input,
                                    ordinal,
                                    |ordinal| {
                                        plan.input_labels(ordinal).ok_or_else(|| {
                                            EvaluationError::Invalid("quantile input is missing")
                                                .into()
                                        })
                                    },
                                    |sample| {
                                        step.receive(sample, control, account)?;
                                        Ok(())
                                    },
                                    control,
                                    account,
                                )?;
                            }
                        }
                        crate::functions::aggregate::quantile_aggregate::Action::Sample(sample) => {
                            output.samples.push(TickSample::computed(sample));
                        }
                        crate::functions::aggregate::quantile_aggregate::Action::Done(
                            annotation,
                        ) => {
                            if let Some(kind) = annotation {
                                run.group_annotation(node, kind, b"")?;
                            }
                            break;
                        }
                    }
                }
            }
            Kind::CountValues {
                plan,
                cache,
                inputs,
            } => {
                let mut step = crate::functions::aggregate::count_values::Step::new(plan, account);
                if let Some(input) = input {
                    for sample in &input.samples {
                        let value = OwnedValue::from_sample_checked(
                            sample.value.as_ref(),
                            control,
                            account,
                            MemoryKind::Workspace,
                        )?;
                        step.receive(
                            crate::plan::rules::EvaluatedSample {
                                ordinal: sample.ordinal,
                                labels: crate::model::sample_labels::SampleLabels::Borrowed(
                                    &inputs[sample.ordinal],
                                ),
                                float_samples: crate::base::statistics::hold_float(
                                    account,
                                    value.as_ref(),
                                ),
                                value,
                                source_time_ms: sample.source_time_ms,
                                source_start_time_ms: sample.value.start_ms(),
                                drop_name: sample.drop_name,
                            },
                            control,
                            account,
                        )?;
                    }
                }
                step.finish_in_order(
                    options,
                    crate::functions::aggregate::count_values::Preparation { cache },
                    control,
                    account,
                )?;
                while let Some(sample) = step.next(time, account) {
                    output.samples.push(TickSample::computed(sample));
                }
            }
        }
        output.set_computed_time(time);
        self.fixed_complete = self.fixed;
        Ok(output)
    }

    pub(super) fn finish(&self, run: &mut FoldRun<'_>) -> Result<(), ExecutionError> {
        let span = run.compiled.expression.arena[self.parameter_node].span;
        match self.operator {
            Operator::Selection(operator) => {
                let productive = self.summary.validate(operator, run.control, run.account)?;
                self.summary.add_selection_annotations(
                    operator,
                    productive,
                    run.notes,
                    span,
                    &run.compiled.expression.source,
                    run.control,
                    run.account,
                )?;
            }
            Operator::Quantile => self.summary.add_quantile_annotations(
                run.notes,
                span,
                &run.compiled.expression.source,
                run.control,
                run.account,
            )?,
            Operator::CountValues => {}
        }
        Ok(())
    }
}
