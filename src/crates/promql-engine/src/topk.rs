// SPDX-License-Identifier: GPL-3.0-or-later
// Selection reducers derive from pinned promql/engine.go and value.go; see NOTICE.
use crate::{
    accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    annotations::{AnnotationBuilder, AnnotationKind},
    binary_labels,
    evaluator::{EvaluatedSample, EvaluationError, EvaluationOptions},
    evaluator_roster::{Descriptor, group_hash},
    float_text::{FloatTextStyle, float_text},
    frontend::{
        Span,
        ast::{Expr, NodeId, ParsedExpression},
        token::TokenKind,
    },
    go_sort_program::{Operation, Program, physical_index},
    label_hash, numerical,
    position_index::PositionIndex,
    result::OwnedValue,
    sample_labels::SampleLabels,
    shared::Strong,
    storage::{Control, Interrupted},
};
use std::{
    cell::RefCell,
    sync::atomic::{AtomicBool, Ordering},
};

fn sample_offset(hash: u64) -> f64 {
    (hash as f64) / (u64::MAX as f64)
}
fn ratio_contains(ratio: f64, offset: f64) -> bool {
    (ratio >= 0.0 && offset < ratio) || (ratio < 0.0 && offset >= 1.0 + ratio)
}
#[cfg(feature = "fixtures")]
pub fn ratio_sampler_fixture(hash: u64, ratio: f64) -> (f64, bool) {
    let offset = sample_offset(hash);
    (offset, ratio_contains(ratio, offset))
}

pub(crate) fn is_selection(expression: &Expr) -> bool {
    matches!(
        expression,
        Expr::Aggregate {
            operator: TokenKind::TOPK
                | TokenKind::BOTTOMK
                | TokenKind::LIMITK
                | TokenKind::LIMIT_RATIO,
            ..
        }
    )
}

pub(crate) struct Parameters {
    constant: bool,
    value: f64,
    minimum: f64,
    maximum: f64,
    nan: bool,
    present: bool,
    samples: Option<crate::statistics::OwnedSamples>,
}

enum SelectionParameter {
    Empty,
    Productive,
    Nan,
    RatioNan,
    Underflow(f64),
    Overflow(f64),
}

impl SelectionParameter {
    fn classify(operator: TokenKind, minimum: f64, maximum: f64, nan: bool) -> Self {
        if operator == TokenKind::LIMIT_RATIO {
            if maximum == 0.0 && minimum == 0.0 {
                Self::Empty
            } else if nan {
                Self::RatioNan
            } else {
                Self::Productive
            }
        } else if maximum < 1.0 {
            Self::Empty
        } else if nan {
            Self::Nan
        } else if minimum <= -9_223_372_036_854_775_808.0 {
            Self::Underflow(minimum)
        } else if maximum >= 9_223_372_036_854_774_784.0 {
            Self::Overflow(maximum)
        } else {
            Self::Productive
        }
    }
}

impl Parameters {
    pub(crate) fn new(constant: bool) -> Self {
        Self {
            constant,
            value: 0.0,
            minimum: f64::MAX,
            maximum: -f64::MAX,
            nan: false,
            present: false,
            samples: None,
        }
    }
    pub(crate) fn push(&mut self, value: f64, account: &QueryAccounting) {
        self.samples.get_or_insert_with(|| {
            crate::statistics::OwnedSamples::new(account, if self.constant { 3 } else { 2 })
        });
        if self.constant {
            self.value = value;
            self.minimum = value;
            self.maximum = value;
        } else {
            self.minimum = numerical::min(self.minimum, value);
            self.maximum = numerical::max(self.maximum, value);
        }
        self.nan |= value.is_nan();
        self.present = true;
    }
    pub(crate) fn fixed_value(&self) -> Option<f64> {
        self.constant.then_some(self.value)
    }
    pub(crate) fn add_quantile_annotations(
        &self,
        annotations: &mut AnnotationBuilder,
        span: Span,
        source: &[u8],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if self.nan {
            annotations.add_invalid_quantile(
                f64::from_bits(0x7ff8_0000_0000_0001),
                span,
                source,
                control,
                account,
            )?;
        }
        if self.maximum > 1.0 && self.present {
            annotations.add_invalid_quantile(self.maximum, span, source, control, account)?;
        }
        if self.minimum < 0.0 && self.present {
            annotations.add_invalid_quantile(self.minimum, span, source, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn add_selection_annotations(
        &self,
        operator: TokenKind,
        productive: bool,
        annotations: &mut AnnotationBuilder,
        span: Span,
        source: &[u8],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if operator != TokenKind::LIMIT_RATIO || !productive {
            return Ok(());
        }
        if self.maximum > 1.0 {
            annotations.add_invalid_ratio(self.maximum, 1.0, span, source, control, account)?;
        }
        if self.minimum < -1.0 {
            annotations.add_invalid_ratio(self.minimum, -1.0, span, source, control, account)?;
        }
        Ok(())
    }

    pub(crate) fn productive_tick(operator: TokenKind, value: f64) -> bool {
        matches!(
            SelectionParameter::classify(operator, value, value, value.is_nan()),
            SelectionParameter::Productive
        )
    }

    pub(crate) fn validate(
        &self,
        operator: TokenKind,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, EvaluationError> {
        let minimum = if self.present { self.minimum } else { 0.0 };
        let maximum = if self.present { self.maximum } else { 0.0 };
        let message = match SelectionParameter::classify(operator, minimum, maximum, self.nan) {
            SelectionParameter::Empty => return Ok(false),
            SelectionParameter::Productive => return Ok(true),
            SelectionParameter::Nan => {
                binary_labels::formatted(format_args!("Parameter value is NaN"), control, account)?
            }
            SelectionParameter::RatioNan => {
                binary_labels::formatted(format_args!("Ratio value is NaN"), control, account)?
            }
            SelectionParameter::Underflow(value) => binary_labels::formatted(
                format_args!(
                    "Scalar value {} underflows int64",
                    float_text(value, FloatTextStyle::Shortest)
                ),
                control,
                account,
            )?,
            SelectionParameter::Overflow(value) => binary_labels::formatted(
                format_args!(
                    "Scalar value {} overflows int64",
                    float_text(value, FloatTextStyle::Shortest)
                ),
                control,
                account,
            )?,
        };
        Err(EvaluationError::Runtime(message))
    }
}

#[derive(Clone, Copy)]
struct Canonical {
    ordinal: usize,
    representative: usize,
}
struct Binding {
    group: usize,
    canonical: Option<Canonical>,
}
pub(crate) struct Plan {
    operator: TokenKind,
    parameters: Parameters,
    productive: bool,
    inputs: AccountedVec<Descriptor>,
    bindings: AccountedVec<Binding>,
    groups: usize,
    hashes: AccountedVec<u64>,
    index: PositionIndex,
    projected_rows: Option<usize>,
    emit_certified: bool,
    cache: RefCell<Option<Strong<Snapshot>>>,
}
impl Plan {
    pub(crate) fn new(
        operator: TokenKind,
        parameters: Parameters,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            operator,
            parameters,
            productive: false,
            inputs: AccountedVec::new(account, MemoryKind::Workspace),
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            groups: 0,
            hashes: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
            projected_rows: None,
            emit_certified: false,
            cache: RefCell::new(None),
        }
    }
    pub(crate) fn input_count(&self) -> usize {
        self.inputs.len()
    }

    pub(crate) fn input_labels(&self, ordinal: usize) -> Option<&crate::result::OwnedLabels> {
        self.inputs.get(ordinal).map(|row| &row.labels)
    }

    pub(crate) fn prepare_current_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        self.clear_prepared(account);
        let result = (|| {
            self.append_rows(rows, expression, node, control, account)?;
            // Current-tick callers validate after the body has completed, preserving the source's
            // late-body error priority.
            self.productive = true;
            Ok(())
        })();
        if result.is_err() {
            self.clear_prepared(account);
        }
        result
    }

    fn append_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let Expr::Aggregate {
            grouping, without, ..
        } = &expression.arena[node].expression
        else {
            unreachable!("typed selection aggregate")
        };
        for row in rows {
            control.check()?;
            account.work(1);
            if !row.available() {
                self.inputs.push(row);
                self.bindings.push(Binding {
                    group: usize::MAX,
                    canonical: None,
                });
                continue;
            }
            let hash = group_hash(&row.labels, grouping.as_deref(), *without, control, account)?;
            let group = if let Some(group) = self.index.find(
                hash,
                |position| Ok(self.hashes[position] == hash),
                control,
                account,
            )? {
                group
            } else {
                let position = self.hashes.len();
                self.hashes.push(hash);
                self.index.insert_new(
                    hash,
                    position,
                    |prior| Ok(self.hashes[prior]),
                    control,
                    account,
                )?;
                position
            };
            self.inputs.push(row);
            self.bindings.push(Binding {
                group,
                canonical: None,
            });
        }
        self.groups = self.hashes.len();
        Ok(())
    }

    fn clear_prepared(&mut self, account: &QueryAccounting) {
        self.inputs = AccountedVec::new(account, MemoryKind::Workspace);
        self.bindings = AccountedVec::new(account, MemoryKind::Workspace);
        self.hashes = AccountedVec::new(account, MemoryKind::Workspace);
        self.groups = 0;
        self.index = PositionIndex::new(account);
        self.productive = false;
        self.projected_rows = None;
        self.emit_certified = false;
        *self.cache.get_mut() = None;
    }

    pub(crate) fn append_current_rows(
        &mut self,
        rows: AccountedVec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        self.append_rows(rows, expression, node, control, account)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
struct Key {
    time: i64,
    start: i64,
    end: i64,
    step: i64,
    position: i64,
}
impl From<(EvaluationOptions, i64)> for Key {
    fn from((options, position): (EvaluationOptions, i64)) -> Self {
        Self {
            time: options.time_ms,
            start: options.start_ms,
            end: options.end_ms,
            step: options.step_ms,
            position,
        }
    }
}
struct Heap {
    indices: AccountedVec<usize>,
}
struct Snapshot {
    _parameter_samples: Option<crate::statistics::OwnedSamples>,
    key: Key,
    k: usize,
    parameter: f64,
    heaps: AccountedVec<Heap>,
    ignored: bool,
    emitted: AtomicBool,
}
#[derive(Clone, Copy)]
enum Stage {
    Parameter,
    Scan,
    Root,
    Program,
    Sort,
    Emit,
    Done,
}
#[derive(Clone, Copy)]
enum Resume {
    Scan,
    Sort,
}
struct Comparison {
    inputs: [usize; 2],
    values: [f64; 2],
    position: usize,
    samples: [Option<crate::statistics::OwnedSamples>; 2],
}
enum Pending {
    Empty,
    Float(f64),
    Histogram,
}
pub(crate) enum Action<'a> {
    Continue,
    Child {
        parameter: bool,
        ordinal: Option<&'a usize>,
    },
    Sample(EvaluatedSample<'a>),
    Done(Option<AnnotationKind>),
}
pub(crate) struct Step<'a> {
    plan: &'a Plan,
    options: EvaluationOptions,
    step_index: i64,
    stage: Stage,
    project: bool,
    vector: bool,
    canonical_rows: Option<&'a [Descriptor]>,
    heaps: AccountedVec<Heap>,
    snapshot: Option<Strong<Snapshot>>,
    retain_snapshot: bool,
    k: usize,
    parameter: f64,
    input: usize,
    group: usize,
    waiting: bool,
    expected: Option<usize>,
    pending: Pending,
    pending_samples: Option<crate::statistics::OwnedSamples>,
    parameter_samples: Option<crate::statistics::OwnedSamples>,
    candidate: f64,
    candidate_samples: Option<crate::statistics::OwnedSamples>,
    program: Option<Program>,
    resume: Resume,
    comparison: Option<Comparison>,
    reply: Option<bool>,
    ignored: bool,
    emit_row: usize,
    emit_group: usize,
    emit_position: usize,
    emitted: Option<EvaluatedSample<'a>>,
}
impl<'a> Step<'a> {
    pub(crate) fn new(
        plan: &'a Plan,
        options: EvaluationOptions,
        step_index: i64,
        project: bool,
        vector: bool,
        canonical_rows: Option<&'a [Descriptor]>,
        account: &QueryAccounting,
    ) -> Self {
        let snapshot = {
            let cache = plan.cache.borrow();
            cache
                .as_ref()
                .filter(|snapshot| snapshot.key == Key::from((options, step_index)))
                .cloned()
        };
        let (stage, parameter) = if !plan.productive {
            (Stage::Done, 0.0)
        } else if let Some(snapshot) = &snapshot {
            (Stage::Emit, snapshot.parameter)
        } else if plan.parameters.constant {
            (Stage::Scan, plan.parameters.value)
        } else {
            (Stage::Parameter, 0.0)
        };
        let k = snapshot
            .as_ref()
            .map_or_else(|| Self::capacity(plan, parameter), |snapshot| snapshot.k);
        Self {
            plan,
            options,
            step_index,
            stage,
            project,
            vector,
            canonical_rows,
            snapshot,
            retain_snapshot: true,
            k,
            parameter,
            heaps: AccountedVec::new(account, MemoryKind::Workspace),
            input: 0,
            group: 0,
            waiting: false,
            expected: None,
            pending: Pending::Empty,
            pending_samples: None,
            parameter_samples: (!matches!(stage, Stage::Parameter | Stage::Done))
                .then(|| crate::statistics::OwnedSamples::new(account, 1)),
            candidate: 0.0,
            candidate_samples: None,
            program: None,
            resume: Resume::Scan,
            comparison: None,
            reply: None,
            ignored: false,
            emit_row: 0,
            emit_group: 0,
            emit_position: 0,
            emitted: None,
        }
    }
    pub(crate) fn new_current(
        plan: &'a Plan,
        options: EvaluationOptions,
        step_index: i64,
        parameter: f64,
        account: &QueryAccounting,
    ) -> Self {
        let mut step = Self::new(plan, options, step_index, false, false, None, account);
        // The caller supplies this tick's already validated parameter and owns all current values.
        step.snapshot = None;
        step.retain_snapshot = false;
        step.stage = Stage::Scan;
        step.parameter = parameter;
        step.k = Self::capacity(plan, parameter);
        step.parameter_samples = Some(crate::statistics::OwnedSamples::new(account, 1));
        step
    }

    fn capacity(plan: &Plan, parameter: f64) -> usize {
        if plan.operator == TokenKind::LIMIT_RATIO {
            if parameter == 0.0 {
                0
            } else {
                plan.inputs.len()
            }
        } else {
            (parameter as usize).min(plan.inputs.len())
        }
    }
    fn native(&self) -> bool {
        matches!(
            self.plan.operator,
            TokenKind::LIMITK | TokenKind::LIMIT_RATIO
        )
    }
    fn request(&mut self, input: usize) -> Action<'a> {
        self.waiting = true;
        self.expected = Some(input);
        self.pending = Pending::Empty;
        self.pending_samples = None;
        Action::Child {
            parameter: false,
            ordinal: Some(&self.plan.inputs[input].ordinal),
        }
    }
    pub(crate) fn receive(
        &mut self,
        sample: EvaluatedSample<'a>,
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
        if matches!(self.stage, Stage::Emit) {
            if self.emitted.is_none() {
                self.emitted = Some(sample);
            }
        } else if matches!(self.pending, Pending::Empty) {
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
                "selection operand changed during replay",
            )),
        }
    }
    fn comparison_value(&mut self) -> Result<f64, EvaluationError> {
        if self.native() && matches!(self.pending, Pending::Histogram) {
            self.pending = Pending::Empty;
            self.pending_samples = None;
            Ok(0.0)
        } else {
            self.float()
        }
    }
    fn start_program(&mut self, program: Program, group: usize, resume: Resume) {
        self.program = Some(program);
        self.group = group;
        self.resume = resume;
        self.stage = Stage::Program;
    }
    fn publish(&mut self, control: &Control, account: &QueryAccounting) -> Result<(), Interrupted> {
        control.check()?;
        let heaps = std::mem::replace(
            &mut self.heaps,
            AccountedVec::new(account, MemoryKind::Workspace),
        );
        let snapshot = Strong::new_in(
            Snapshot {
                _parameter_samples: self
                    .parameter_samples
                    .as_ref()
                    .map(|_| crate::statistics::OwnedSamples::new(account, 1)),
                key: (self.options, self.step_index).into(),
                k: self.k,
                parameter: self.parameter,
                heaps,
                ignored: self.ignored,
                emitted: AtomicBool::new(false),
            },
            Some(&AllocationContext::new(account, MemoryKind::Workspace)),
        );
        if self.retain_snapshot {
            *self.plan.cache.borrow_mut() = Some(snapshot.clone());
        }
        self.snapshot = Some(snapshot);
        self.stage = Stage::Emit;
        Ok(())
    }
    fn next_winner(
        &mut self,
        target: Option<usize>,
        sources: Option<&[usize]>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, Interrupted> {
        let snapshot = self
            .snapshot
            .as_ref()
            .expect("completed selection snapshot");
        let target = target.filter(|_| {
            self.plan.emit_certified
                && self.project
                && self.vector
                && snapshot.emitted.load(Ordering::Relaxed)
        });
        if let Some(target) = target
            && self.emit_row < target
        {
            self.emit_row = target;
            self.emit_group = 0;
            self.emit_position = 0;
        }
        let target_group = if target == Some(self.emit_row) {
            sources.and_then(|sources| {
                account.work(1);
                self.canonical_rows
                    .and_then(|rows| rows.get(self.emit_row))
                    .and_then(|row| sources.get(row.sources.start))
                    .and_then(|&input| self.plan.bindings.get(input))
                    .map(|binding| binding.group)
            })
        } else {
            None
        };
        if let Some(group) = target_group
            && self.emit_group < group
        {
            self.emit_group = group;
            self.emit_position = 0;
        }
        loop {
            control.check()?;
            account.work(1);
            if target_group.is_some_and(|group| self.emit_group > group) {
                return Ok(None);
            }
            if target.is_some_and(|target| self.emit_row > target) {
                return Ok(None);
            }
            if self.project
                && let Some(rows) = self.plan.projected_rows
                && self.emit_row >= rows
            {
                return Ok(None);
            }
            let Some(heap) = snapshot.heaps.get(self.emit_group) else {
                if self.project && self.plan.projected_rows.is_some() {
                    self.emit_row += 1;
                    self.emit_group = 0;
                    self.emit_position = 0;
                    continue;
                }
                return Ok(None);
            };
            let Some(&input) = heap.indices.get(self.emit_position) else {
                self.emit_group += 1;
                self.emit_position = 0;
                continue;
            };
            self.emit_position += 1;
            if self.project && self.plan.projected_rows.is_some() {
                let canonical = self.plan.bindings[input]
                    .canonical
                    .expect("productive canonical binding");
                if canonical.ordinal != self.emit_row {
                    continue;
                }
            }
            return Ok(Some(input));
        }
    }
    pub(crate) fn advance(
        &mut self,
        target: Option<usize>,
        sources: Option<&[usize]>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        let count = self.plan.inputs.len();
        self.advance_in_order(
            target,
            sources,
            count,
            |position| position,
            control,
            account,
        )
    }

    pub(crate) fn advance_in_order(
        &mut self,
        target: Option<usize>,
        sources: Option<&[usize]>,
        count: usize,
        ordinal: impl Fn(usize) -> usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        control.check()?;
        account.work(1);
        match self.stage {
            Stage::Parameter => {
                if !self.waiting {
                    self.waiting = true;
                    self.expected = None;
                    return Ok(Action::Child {
                        parameter: true,
                        ordinal: None,
                    });
                }
                self.waiting = false;
                self.parameter = self.float()?;
                self.parameter_samples = self.pending_samples.take();
                self.k = Self::capacity(self.plan, self.parameter);
                self.stage = Stage::Scan;
            }
            Stage::Scan => {
                if self.k == 0 {
                    self.publish(control, account)?;
                    return Ok(Action::Continue);
                }
                if self.heaps.is_empty() {
                    for _ in 0..self.plan.groups {
                        control.check()?;
                        account.work(1);
                        self.heaps.push(Heap {
                            indices: AccountedVec::new(account, MemoryKind::Workspace),
                        });
                    }
                }
                if self.input == count {
                    self.group = 0;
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
                let group = self.plan.bindings[candidate].group;
                let pending_samples = self.pending_samples.take();
                match std::mem::replace(&mut self.pending, Pending::Empty) {
                    Pending::Empty => self.input += 1,
                    Pending::Histogram if !self.native() => {
                        self.ignored = true;
                        self.input += 1;
                    }
                    value => {
                        let value = match value {
                            Pending::Float(value) => value,
                            Pending::Histogram => 0.0,
                            Pending::Empty => unreachable!(),
                        };
                        if self.plan.operator == TokenKind::LIMIT_RATIO {
                            let hash = label_hash::full(
                                &self.plan.inputs[candidate].labels,
                                control,
                                account,
                            )?;
                            let offset = sample_offset(hash);
                            let ratio = self.parameter.clamp(-1.0, 1.0);
                            if !ratio_contains(ratio, offset) {
                                self.input += 1;
                                return Ok(Action::Continue);
                            }
                        }
                        let heap = &mut self.heaps[group].indices;
                        if heap.len() < self.k {
                            heap.push_with_capacity_hint(candidate, self.k);
                            let program = Program::heap_push(heap.len() as u64);
                            self.input += 1;
                            self.start_program(program, group, Resume::Scan);
                        } else if self.native() {
                            self.input += 1;
                        } else {
                            self.candidate = value;
                            self.candidate_samples = pending_samples;
                            self.group = group;
                            self.stage = Stage::Root;
                        }
                    }
                }
            }
            Stage::Root => {
                if !self.waiting {
                    return Ok(self.request(self.heaps[self.group].indices[0]));
                }
                self.waiting = false;
                let root = self.float()?;
                let _root_samples = self.pending_samples.take();
                let replace = (if self.plan.operator == TokenKind::TOPK {
                    root < self.candidate
                } else {
                    root > self.candidate
                }) || root.is_nan() && !self.candidate.is_nan();
                self.candidate_samples = None;
                if replace {
                    self.heaps[self.group].indices[0] = ordinal(self.input);
                }
                self.input += 1;
                if replace && self.k > 1 {
                    self.start_program(
                        Program::heap_fix(0, self.heaps[self.group].indices.len() as u64),
                        self.group,
                        Resume::Scan,
                    );
                } else {
                    self.stage = Stage::Scan;
                }
            }
            Stage::Program => {
                if let Some(comparison) = &mut self.comparison {
                    if self.waiting {
                        self.waiting = false;
                        let position = comparison.position;
                        let value = self.comparison_value()?;
                        let comparison = self.comparison.as_mut().expect("comparison continuation");
                        comparison.values[position] = value;
                        comparison.samples[position] = self.pending_samples.take();
                        comparison.position += 1;
                    }
                    let comparison = self.comparison.as_ref().expect("comparison continuation");
                    if comparison.position < 2 {
                        return Ok(self.request(comparison.inputs[comparison.position]));
                    }
                    let [left, right] = comparison.values;
                    self.reply = Some(
                        left.is_nan()
                            || if self.plan.operator == TokenKind::BOTTOMK {
                                left > right
                            } else {
                                left < right
                            },
                    );
                    self.comparison = None;
                    return Ok(Action::Continue);
                }
                match self
                    .program
                    .as_mut()
                    .expect("active ordering program")
                    .next(self.reply.take())
                {
                    Operation::Step => (),
                    Operation::Swap(left, right) => {
                        let heap = &mut self.heaps[self.group].indices;
                        let (left, right) = (
                            physical_index(left, heap.len()),
                            physical_index(right, heap.len()),
                        );
                        heap.swap(left, right);
                    }
                    Operation::Less(left, right) => {
                        let heap = &self.heaps[self.group].indices;
                        let (left, right) = (
                            physical_index(left, heap.len()),
                            physical_index(right, heap.len()),
                        );
                        let mut inputs = [heap[left], heap[right]];
                        if matches!(self.resume, Resume::Sort) {
                            inputs.swap(0, 1);
                        }
                        self.comparison = Some(Comparison {
                            inputs,
                            values: [0.0; 2],
                            samples: [None, None],
                            position: 0,
                        });
                    }
                    Operation::Done => {
                        self.program = None;
                        self.stage = match self.resume {
                            Resume::Scan => Stage::Scan,
                            Resume::Sort => {
                                self.group += 1;
                                Stage::Sort
                            }
                        };
                    }
                }
            }
            Stage::Sort => {
                if self.native() || self.group == self.heaps.len() {
                    self.publish(control, account)?;
                } else if self.heaps[self.group].indices.len() > 1 {
                    self.start_program(
                        Program::sort(self.heaps[self.group].indices.len() as u64),
                        self.group,
                        Resume::Sort,
                    );
                } else {
                    self.group += 1;
                }
            }
            Stage::Emit => {
                if self.waiting {
                    self.waiting = false;
                    let input = self.expected.expect("requested selection winner");
                    let mut sample = self.emitted.take().ok_or(EvaluationError::Invalid(
                        "selection winner changed during replay",
                    ))?;
                    if !self.native() && !matches!(sample.value, OwnedValue::Float(_)) {
                        return Err(EvaluationError::Invalid(
                            "selection winner changed during replay",
                        ));
                    }
                    sample.ordinal = input;
                    if self.project
                        && let Some(canonical) = self.plan.bindings[input].canonical
                    {
                        if self.vector {
                            let kind = if matches!(sample.value, OwnedValue::Float(_)) {
                                1
                            } else {
                                2
                            };
                            if !self
                                .canonical_rows
                                .expect("frozen canonical selection rows")[canonical.ordinal]
                                .heads
                                .accepts(kind, self.options.time_ms)
                            {
                                return Ok(Action::Continue);
                            }
                            self.emit_row += 1;
                            self.emit_group = 0;
                            self.emit_position = 0;
                        }
                        let representative = &self.plan.inputs[canonical.representative];
                        sample.ordinal = canonical.ordinal;
                        control.check()?;
                        sample.labels = SampleLabels::Borrowed(&representative.labels);
                        sample.drop_name = representative.drop_name;
                    }
                    sample.source_time_ms = self.options.time_ms;
                    sample.source_start_time_ms = 0;
                    return Ok(Action::Sample(sample));
                }
                let Some(input) = self.next_winner(target, sources, control, account)? else {
                    self.stage = Stage::Done;
                    return Ok(Action::Continue);
                };
                return Ok(self.request(input));
            }
            Stage::Done => {
                if self.plan.emit_certified && self.project && self.vector {
                    control.check()?;
                    if let Some(snapshot) = &self.snapshot {
                        // A cached selection alone does not validate its full delivery.
                        snapshot.emitted.store(true, Ordering::Relaxed);
                    }
                }
                let ignored = self
                    .snapshot
                    .as_ref()
                    .map_or(self.ignored, |snapshot| snapshot.ignored);
                return Ok(Action::Done(ignored.then_some(
                    AnnotationKind::HistogramIgnoredInAggregation(self.plan.operator),
                )));
            }
        }
        Ok(Action::Continue)
    }
}

#[cfg(test)]
mod emission_tests {
    use super::*;
    use crate::{
        accounting::EngineAccounting, histogram::FloatHistogram, sample_labels::SampleLabels,
        statistics::OwnedSamples, test_storage::group_preparation as fixture,
        value::SampleValueRef,
    };

    struct Fixture {
        plan: Plan,
        parameter: f64,
    }

    #[test]
    fn ranking_snapshot_traits_and_accounted_layouts_remain_explicit() {
        fn send<T: Send>() {}
        fn shared<T: Send + Sync>() {}
        send::<Plan>();
        shared::<Snapshot>();
        shared::<Strong<Snapshot>>();
        println!(
            "{{\"ranking_plan\":{},\"ranking_plan_allocation\":{},\"ranking_snapshot\":{},\"ranking_snapshot_allocation\":{},\"ranking_step\":{},\"ranking_step_allocation\":{}}}",
            size_of::<Plan>(),
            crate::accounting::AccountedBox::<Plan>::allocation_bytes(),
            size_of::<Snapshot>(),
            Strong::<Snapshot>::allocation_bytes(),
            size_of::<Step<'static>>(),
            crate::accounting::AccountedBox::<Step<'static>>::allocation_bytes()
        );
    }

    impl Fixture {
        fn new(operator: TokenKind, width: Option<usize>, account: &QueryAccounting) -> Self {
            let (name, parameter) = match operator {
                TokenKind::TOPK => ("topk", 1.0),
                TokenKind::BOTTOMK => ("bottomk", 1.0),
                TokenKind::LIMITK => ("limitk", 2.0),
                TokenKind::LIMIT_RATIO => ("limit_ratio", 1.0),
                _ => unreachable!(),
            };
            let control = Control::default();
            let expression =
                fixture::expression(&format!("{name}({parameter},m)"), account, &control);
            let raw = width.map_or_else(
                || vec![vec![], vec![]],
                |width| {
                    let suffix = vec![
                        (b"zzempty".to_vec(), vec![]),
                        (b"zzpad".to_vec(), vec![b'p'; width]),
                    ];
                    let mut first = vec![
                        (b"__name__".to_vec(), b"m".to_vec()),
                        (b"a".to_vec(), b"b\xffx\xffy".to_vec()),
                    ];
                    first.extend(suffix.clone());
                    if width == 13 {
                        vec![
                            vec![(b"a".to_vec(), b"Aaaaa\0\0\0\0\0\0\0\0".to_vec())],
                            vec![(
                                b"a".to_vec(),
                                b"Bbbbb\x1d\x3c\xa5\x95\x96\x2f\x43\xdd".to_vec(),
                            )],
                        ]
                    } else {
                        vec![first.clone(), first]
                    }
                },
            );
            let rows = fixture::rows(raw, account, &control);
            assert_eq!(rows[0].hash, rows[1].hash);
            if width == Some(13) {
                assert_ne!(fixture::raw(&rows[0].labels), fixture::raw(&rows[1].labels));
                assert_eq!(rows[0].hash, 0x9c71_0b2e_3747_e3bd);
            }
            let mut plan = Plan::new(operator, Parameters::new(true), account);
            plan.prepare_current_rows(rows, &expression, expression.root, &control, account)
                .unwrap();
            Self { plan, parameter }
        }
    }

    fn options(time_ms: i64) -> EvaluationOptions {
        EvaluationOptions {
            time_ms,
            start_ms: 0,
            end_ms: 2000,
            step_ms: 1000,
            lookback_ms: 1,
            start_timestamps: true,
            delayed_name_removal: false,
        }
    }

    fn value(index: usize, flip: bool) -> f64 {
        if (index == 1) != flip { 2.0 } else { 1.0 }
    }

    fn source<'a>(
        plan: &'a Plan,
        index: usize,
        histogram: bool,
        flip: bool,
        account: &QueryAccounting,
    ) -> EvaluatedSample<'a> {
        let value = if histogram {
            let histogram = FloatHistogram {
                count: 1.0,
                sum: value(index, flip),
                ..FloatHistogram::default()
            };
            OwnedValue::copy_from(
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                account,
                MemoryKind::Workspace,
            )
        } else {
            OwnedValue::Float(value(index, flip))
        };
        EvaluatedSample {
            ordinal: plan.inputs[index].ordinal,
            labels: SampleLabels::Borrowed(&plan.inputs[index].labels),
            value,
            float_samples: (!histogram).then(|| OwnedSamples::new(account, 1)),
            source_time_ms: -123,
            source_start_time_ms: -456,
            drop_name: !plan.inputs[index].drop_name,
        }
    }

    fn grouped_plan(
        operator: TokenKind,
        groups: usize,
        members: usize,
        k: usize,
        account: &QueryAccounting,
    ) -> Plan {
        let control = Control::default();
        let name = if operator == TokenKind::TOPK {
            "topk"
        } else {
            "bottomk"
        };
        let expression =
            fixture::expression(&format!("{name} by(region)({k},m)"), account, &control);
        let labels = |input: usize| {
            vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"id".to_vec(), input.to_string().into_bytes()),
                (
                    b"region".to_vec(),
                    (input % groups).to_string().into_bytes(),
                ),
            ]
        };
        let count = members * groups;
        let mut rows = fixture::rows((0..count).map(labels).collect(), account, &control);
        for (input, row) in rows.iter_mut().enumerate() {
            row.ordinal = 1 + 3 * input;
            row.kinds = 1;
        }
        let mut plan = Plan::new(operator, Parameters::new(true), account);
        plan.prepare_current_rows(rows, &expression, expression.root, &control, account)
            .unwrap();
        plan
    }

    fn grouped_value(plan: &Plan, input: usize) -> f64 {
        let value = (input + 1) as f64;
        if plan.operator == TokenKind::TOPK {
            value
        } else {
            -value
        }
    }

    struct Delivery {
        output: Vec<usize>,
        requests: Vec<usize>,
        held: u64,
    }

    fn grouped_delivery(step: &mut Step<'_>, offset: f64, account: &QueryAccounting) -> Delivery {
        let control = Control::default();
        let mut output = Vec::new();
        let mut requests = Vec::new();
        for _ in 0..100_000 {
            match step.advance(None, None, &control, account).unwrap() {
                Action::Continue => (),
                Action::Child { parameter, ordinal } => {
                    assert!(!parameter);
                    let input = step
                        .plan
                        .inputs
                        .iter()
                        .position(|row| Some(&row.ordinal) == ordinal)
                        .unwrap();
                    let fresh = step.snapshot.is_some();
                    requests.push(input);
                    let mut sample = source(step.plan, input, false, false, account);
                    sample.value = OwnedValue::Float(
                        grouped_value(step.plan, input) + if fresh { offset } else { 0.0 },
                    );
                    step.receive(sample, &control, account).unwrap();
                }
                Action::Sample(sample) => {
                    let input = sample.ordinal;
                    let row = &step.plan.inputs[input];
                    assert_eq!(fixture::raw(&sample.labels), fixture::raw(&row.labels));
                    assert!(matches!(sample.labels, SampleLabels::Borrowed(owner)
                        if std::ptr::eq(owner, &row.labels)));
                    assert_eq!(sample.drop_name, !row.drop_name);
                    assert_eq!(sample.source_time_ms, step.options.time_ms);
                    assert_eq!(sample.source_start_time_ms, 0);
                    let OwnedValue::Float(value) = sample.value else {
                        panic!("float winner")
                    };
                    assert_eq!(
                        value.to_bits(),
                        (grouped_value(step.plan, input) + offset).to_bits()
                    );
                    assert!(sample.float_samples.is_some());
                    output.push(input);
                }
                Action::Done(annotation) => {
                    assert!(annotation.is_none());
                    return Delivery {
                        output,
                        requests,
                        held: account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    };
                }
            }
        }
        panic!("grouped ranking delivery exceeded finite progress guard");
    }

    #[test]
    fn ranking_capacity_keeps_equivalent_results_and_snapshot_ownership() {
        struct Observation {
            operator: TokenKind,
            members: usize,
            k: usize,
            retained: u64,
            deliveries: Vec<(Vec<usize>, Vec<usize>)>,
            work: Vec<u64>,
        }
        let workspace = |account: &QueryAccounting| {
            account.snapshot().memory[MemoryKind::Workspace as usize].current
        };
        let mut observations = Vec::new();
        for operator in [TokenKind::TOPK, TokenKind::BOTTOMK] {
            for members in [1, 5] {
                // A parameter below one never reaches a step: the rule node answers it alone.
                for k in [1, 2, 3, 4, 5, 8] {
                    if k == 8 && members != 5 {
                        continue;
                    }
                    let account = EngineAccounting::default().query();
                    let plan = grouped_plan(operator, 8, members, k, &account);
                    let baseline = workspace(&account);
                    let kept = members.min(k);
                    let mut expected: Vec<_> = (0..8 * members)
                        .filter(|input| input / 8 >= members - kept)
                        .collect();
                    expected.sort_unstable();
                    let mut retained = 0;
                    let mut deliveries = Vec::new();
                    let mut work = Vec::new();
                    for (phase, (clock, offset)) in
                        [(0, 10.0), (0, 20.0), (1000, 30.0)].into_iter().enumerate()
                    {
                        let before = account.snapshot().work;
                        let mut step = Step::new_current(
                            &plan,
                            options(clock),
                            clock / 1000,
                            k as f64,
                            &account,
                        );
                        let delivery = grouped_delivery(&mut step, offset, &account);
                        drop(step);
                        work.push(account.snapshot().work - before);
                        assert_eq!(workspace(&account), baseline);
                        let mut selected = delivery.output.clone();
                        selected.sort_unstable();
                        assert_eq!(selected, expected);
                        let held = delivery.held - baseline;
                        if phase == 0 {
                            retained = held;
                        } else {
                            assert_eq!(held, retained);
                        }
                        deliveries.push((delivery.output, delivery.requests));
                    }
                    println!(
                        "{{\"ranking_capacity\":true,\"operator\":\"{}\",\"members\":{members},\"k\":{k},\"retained\":{retained},\"requests\":{:?},\"work\":{work:?}}}",
                        if operator == TokenKind::TOPK {
                            "topk"
                        } else {
                            "bottomk"
                        },
                        deliveries
                            .iter()
                            .map(|(_, requests)| requests.len())
                            .collect::<Vec<_>>()
                    );
                    drop(plan);
                    account.snapshot().assert_memory_released();
                    assert_eq!(account.current_samples(), 0);
                    observations.push(Observation {
                        operator,
                        members,
                        k,
                        retained,
                        deliveries,
                        work,
                    });
                }
            }
        }
        assert_eq!(observations.len(), 22);
        let mut compared = Vec::new();
        for operator in [TokenKind::TOPK, TokenKind::BOTTOMK] {
            for (members, small_k, large_k) in [(1, 1, 4), (1, 2, 4), (1, 3, 4), (5, 5, 8)] {
                let find = |k| {
                    observations
                        .iter()
                        .find(|row| {
                            row.operator == operator && row.members == members && row.k == k
                        })
                        .unwrap()
                };
                let (small, large) = (find(small_k), find(large_k));
                assert_eq!(small.deliveries, large.deliveries);
                assert_eq!(small.work, large.work);
                compared.push((small.retained, large.retained));
            }
        }
        assert!(
            compared.iter().all(|(small, large)| small < large),
            "equivalent smaller ranking limits must retain less Workspace: {compared:?}"
        );
    }

    struct Collected<'a> {
        samples: Vec<EvaluatedSample<'a>>,
        acquired: u64,
        exact_borrows: bool,
        requests: usize,
    }

    fn collect<'a>(
        fixture: &'a Fixture,
        histogram: bool,
        clock: i64,
        flip: bool,
        account: &QueryAccounting,
    ) -> Collected<'a> {
        let control = Control::default();
        let plan = &fixture.plan;
        let mut step = Step::new_current(
            plan,
            options(clock),
            clock / 1000,
            fixture.parameter,
            account,
        );
        let mut collected = Collected {
            samples: vec![],
            acquired: 0,
            exact_borrows: true,
            requests: 0,
        };
        loop {
            let input = step.expected;
            let before = account.snapshot();
            match step.advance(None, None, &control, account).unwrap() {
                Action::Continue => (),
                Action::Child { parameter, ordinal } => {
                    assert!(!parameter);
                    let index = plan
                        .inputs
                        .iter()
                        .position(|row| Some(&row.ordinal) == ordinal)
                        .unwrap();
                    collected.requests += 1;
                    step.receive(
                        source(plan, index, histogram, flip, account),
                        &control,
                        account,
                    )
                    .unwrap();
                }
                Action::Sample(sample) => {
                    let index = input.expect("fresh selected input");
                    let representative = &plan.inputs[index];
                    assert_eq!(
                        fixture::raw(&sample.labels),
                        fixture::raw(&representative.labels)
                    );
                    assert_eq!(sample.ordinal, index);
                    assert_eq!(sample.drop_name, !representative.drop_name);
                    assert_eq!(
                        (sample.source_time_ms, sample.source_start_time_ms),
                        (clock, 0)
                    );
                    assert_eq!(sample.float_samples.is_some(), !histogram);
                    match &sample.value {
                        OwnedValue::Float(actual) => {
                            assert_eq!(actual.to_bits(), value(index, flip).to_bits())
                        }
                        OwnedValue::Histogram(actual) => {
                            assert_eq!(actual.as_ref().sum.to_bits(), value(index, flip).to_bits());
                            assert_eq!(actual.as_ref().count, 1.0);
                        }
                    }
                    collected.acquired += account
                        .snapshot()
                        .memory
                        .iter()
                        .zip(before.memory)
                        .map(|(new, old)| new.acquired - old.acquired)
                        .sum::<u64>();
                    collected.exact_borrows &= matches!(sample.labels,
                        SampleLabels::Borrowed(owner) if std::ptr::eq(owner, &representative.labels));
                    collected.samples.push(sample);
                }
                Action::Done(ignored) => {
                    assert!(ignored.is_none());
                    break;
                }
            }
        }
        collected
    }

    #[test]
    fn selection_emission_preserves_input_metadata_before_copy_guard() {
        let mut costs = vec![];
        for operator in [
            TokenKind::TOPK,
            TokenKind::BOTTOMK,
            TokenKind::LIMITK,
            TokenKind::LIMIT_RATIO,
        ] {
            for width in [None, Some(0), Some(13), Some(16), Some(4096)] {
                for histogram in [false, true] {
                    if histogram && matches!(operator, TokenKind::TOPK | TokenKind::BOTTOMK) {
                        continue;
                    }
                    let account = EngineAccounting::default().query();
                    let fixture = Fixture::new(operator, width, &account);
                    let output = collect(&fixture, histogram, 0, false, &account);
                    let count = if matches!(operator, TokenKind::TOPK | TokenKind::BOTTOMK) {
                        1
                    } else {
                        2
                    };
                    assert_eq!(output.samples.len(), count);
                    assert!(output.requests > output.samples.len());
                    costs.push((
                        operator,
                        width,
                        histogram,
                        output.acquired,
                        output.exact_borrows,
                    ));
                    drop(output);
                    drop(fixture);
                    account.snapshot().assert_memory_released();
                }
            }
        }
        println!(
            "complete selection emission scenarios={} {costs:?}",
            costs.len()
        );
        assert_eq!(costs.len(), 30);
        assert!(
            costs.iter().all(|case| case.3 == 0 && case.4),
            "selection emission must borrow exact raw owners without allocation"
        );
    }

    #[test]
    fn selection_emission_keeps_fresh_values_and_independent_mutation() {
        let account = EngineAccounting::default().query();
        let fixture = Fixture::new(TokenKind::TOPK, Some(4096), &account);
        let original = fixture::raw(&fixture.plan.inputs[0].labels);
        let mut cold = collect(&fixture, false, 0, false, &account);
        let next = collect(&fixture, false, 1000, true, &account);
        assert_eq!((cold.samples.len(), next.samples.len()), (1, 1));
        assert_eq!((cold.samples[0].ordinal, next.samples[0].ordinal), (1, 0));
        let bits = |output: &Collected<'_>| match output.samples[0].value {
            OwnedValue::Float(value) => value.to_bits(),
            _ => unreachable!(),
        };
        assert_eq!(
            (bits(&cold), bits(&next)),
            (2.0f64.to_bits(), 2.0f64.to_bits())
        );
        assert_eq!(fixture::raw(&cold.samples[0].labels), original);
        cold.samples[0]
            .labels
            .make_owned(&account, &Control::default())
            .unwrap()
            .set(
                b"a",
                b"changed",
                &account,
                MemoryKind::Workspace,
                &Control::default(),
            )
            .unwrap();
        assert_eq!(fixture::raw(&fixture.plan.inputs[0].labels), original);
        assert_eq!(fixture::raw(&fixture.plan.inputs[1].labels), original);
        assert_eq!(fixture::raw(&next.samples[0].labels), original);
        drop((cold, next));
        drop(fixture);
        account.snapshot().assert_memory_released();
    }

    fn ready_emit<'a>(fixture: &'a Fixture, account: &QueryAccounting) -> Step<'a> {
        let plan = &fixture.plan;
        let control = Control::default();
        let mut step = Step::new_current(plan, options(0), 0, fixture.parameter, account);
        loop {
            match step.advance(None, None, &control, account).unwrap() {
                Action::Continue => (),
                Action::Child { parameter, ordinal } => {
                    assert!(!parameter);
                    let index = plan
                        .inputs
                        .iter()
                        .position(|row| Some(&row.ordinal) == ordinal)
                        .unwrap();
                    step.receive(
                        source(plan, index, false, false, account),
                        &control,
                        account,
                    )
                    .unwrap();
                    if matches!(step.stage, Stage::Emit) {
                        return step;
                    }
                }
                _ => panic!("selection must request its fresh winner before emission"),
            }
        }
    }

    #[test]
    fn selection_emission_reports_replay_errors_without_allocation() {
        for scenario in 0..3 {
            let account = EngineAccounting::default().query();
            let fixture = Fixture::new(TokenKind::TOPK, Some(4096), &account);
            let mut step = ready_emit(&fixture, &account);
            if scenario == 1 {
                step.emitted = None;
            } else if scenario == 2 {
                step.emitted.as_mut().unwrap().value =
                    source(&fixture.plan, 1, true, false, &account).value;
                step.emitted.as_mut().unwrap().float_samples = None;
            }
            let control = Control::default();
            let before = account.snapshot();
            let result = crate::test_storage::interrupt_after_work(&account, &control, 1, || {
                step.advance(None, None, &control, &account)
            });
            assert_eq!(account.snapshot().work - before.work, 1);
            match (scenario, result) {
                // The received winner is published after the entry poll; the next call polls.
                (0, Ok(Action::Sample(_))) => (),
                (
                    1 | 2,
                    Err(EvaluationError::Invalid("selection winner changed during replay")),
                ) => (),
                _ => panic!("selection emission changed replay/error precedence: {scenario}"),
            }
            assert!(
                account
                    .snapshot()
                    .memory
                    .iter()
                    .zip(before.memory)
                    .all(|(new, old)| new.acquired == old.acquired)
            );
            drop(step);
            drop(fixture);
            account.snapshot().assert_memory_released();
        }
    }
}

#[cfg(test)]
mod preparation_tests {
    use super::*;
    use crate::{accounting::EngineAccounting, test_storage::group_preparation as fixture};

    #[test]
    fn preparation_preserves_full_inputs_before_discarded_key_allocation_guard() {
        let mut costs = Vec::new();
        for (operator, name) in [
            (TokenKind::TOPK, "topk"),
            (TokenKind::BOTTOMK, "bottomk"),
            (TokenKind::LIMITK, "limitk"),
            (TokenKind::LIMIT_RATIO, "limit_ratio"),
        ] {
            for count in [1, 32] {
                for unique in [false, true] {
                    for fields in [4, 63, 64, 65, 128] {
                        for without in [false, true] {
                            for width in [16, 4096] {
                                let engine = EngineAccounting::default();
                                let account = engine.query();
                                let control = Control::default();
                                let expression = fixture::expression(
                                    &fixture::query(name, fields, without),
                                    &account,
                                    &control,
                                );
                                let rows = fixture::population(
                                    count, width, fields, unique, &account, &control,
                                );
                                let expected = fixture::identities(&rows);
                                let mut parameters = Parameters::new(true);
                                parameters.push(2.0, &account);
                                let mut plan = Plan::new(operator, parameters, &account);
                                let before = account.snapshot();
                                plan.prepare_current_rows(
                                    rows,
                                    &expression,
                                    expression.root,
                                    &control,
                                    &account,
                                )
                                .unwrap();
                                let after = account.snapshot();
                                assert_eq!(fixture::identities(&plan.inputs), expected);
                                assert_eq!(plan.groups, if unique { count } else { 1 });
                                assert_eq!(
                                    plan.bindings
                                        .iter()
                                        .map(|binding| binding.group)
                                        .collect::<Vec<_>>(),
                                    (0..count)
                                        .map(|position| if unique { position } else { 0 })
                                        .collect::<Vec<_>>()
                                );
                                let acquired = after.memory[MemoryKind::Workspace as usize]
                                    .acquired
                                    - before.memory[MemoryKind::Workspace as usize].acquired;
                                assert!(after.memory.iter().all(|memory| !memory.overflowed));
                                costs.push((name, count, unique, fields, without, width, acquired));
                                eprintln!(
                                    "ranking-preparation operator={name} count={count} unique={unique} fields={fields} without={without} width={width} acquired={acquired}"
                                );
                                drop((plan, expression));
                                account.snapshot().assert_memory_released();
                                drop(account);
                                engine.snapshot().assert_memory_released();
                            }
                        }
                    }
                }
            }
        }
        assert_eq!(costs.len(), 320);
        eprintln!("complete ranking-preparation constructor controls:320");
        for pair in costs.chunks_exact(2) {
            assert_eq!(
                pair[0].6, pair[1].6,
                "discarded ranking keys must not acquire selected-value width: {:?}",
                pair
            );
        }
    }

    #[test]
    fn preparation_preserves_raw_hash_groups_and_position_bindings() {
        for case in 0..6 {
            for reverse in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let (rows, groups, bindings, grouping) =
                    fixture::raw_case(case, reverse, &account, &control);
                let expected = fixture::identities(&rows);
                let expression =
                    fixture::expression(&format!("topk {grouping}(2,m)"), &account, &control);
                let mut parameters = Parameters::new(true);
                parameters.push(2.0, &account);
                let mut plan = Plan::new(TokenKind::TOPK, parameters, &account);
                plan.prepare_current_rows(rows, &expression, expression.root, &control, &account)
                    .unwrap();
                assert_eq!(fixture::identities(&plan.inputs), expected);
                assert_eq!(plan.groups, groups.len());
                assert_eq!(
                    plan.bindings
                        .iter()
                        .map(|binding| binding.group)
                        .collect::<Vec<_>>(),
                    bindings
                );
                drop((plan, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }
    #[test]
    fn preparation_checks_hash_before_parameter_errors_and_releases_consumed_rows() {
        for parameter in [0.0, f64::NAN, f64::INFINITY] {
            for boundary in 0..4 {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let expression = fixture::expression("topk by(job)(2,m)", &account, &control);
                let mut parameters = Parameters::new(true);
                parameters.push(parameter, &account);
                let mut plan = Plan::new(TokenKind::TOPK, Parameters::new(true), &account);
                let inputless = account.snapshot().memory[MemoryKind::Workspace as usize].current;
                let rows = fixture::population(8, 65_536, 4, false, &account, &control);
                let Expr::Aggregate {
                    grouping, without, ..
                } = &expression.arena[expression.root].expression
                else {
                    unreachable!()
                };
                let start = account.snapshot().work;
                group_hash(
                    &rows[0].labels,
                    grouping.as_deref(),
                    *without,
                    &control,
                    &account,
                )
                .unwrap();
                let hash_work = account.snapshot().work - start;
                let before = account.snapshot();
                let operation = || {
                    plan.prepare_current_rows(
                        rows,
                        &expression,
                        expression.root,
                        &control,
                        &account,
                    )
                };
                let result = match boundary {
                    0 => operation(),
                    1 => {
                        crate::test_storage::interrupt_after_work(&account, &control, 1, operation)
                    }
                    2 => crate::test_storage::interrupt_after_work(
                        &account, &control, 8192, operation,
                    ),
                    _ => crate::test_storage::interrupt_after_work(
                        &account,
                        &control,
                        1 + hash_work,
                        operation,
                    ),
                };
                if boundary != 0 {
                    assert_eq!(
                        result,
                        Err(EvaluationError::Interrupted(Interrupted::Cancelled))
                    );
                    assert!(plan.inputs.is_empty() && plan.bindings.is_empty() && plan.groups == 0);
                    assert_eq!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].current,
                        inputless
                    );
                    assert_eq!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].acquired,
                        before.memory[MemoryKind::Workspace as usize].acquired
                    );
                } else {
                    // The rule node validates the parameter summary after the body, as Go does.
                    result.unwrap();
                    assert_eq!(plan.inputs.len(), 8);
                    assert_eq!(plan.bindings.len(), 8);
                    assert_eq!(plan.groups, 1);
                    assert!(account.snapshot().work - before.work >= 8 * hash_work);
                    let validated = parameters.validate(TokenKind::TOPK, &control, &account);
                    if parameter == 0.0 {
                        assert_eq!(validated, Ok(false));
                    } else {
                        let Err(EvaluationError::Runtime(message)) = &validated else {
                            panic!("parameter error after grouping: {validated:?}")
                        };
                        assert_eq!(
                            &**message,
                            if parameter.is_nan() {
                                b"Parameter value is NaN".as_slice()
                            } else {
                                b"Scalar value +Inf overflows int64".as_slice()
                            }
                        );
                    }
                }
                drop((plan, parameters, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn preparation_distinguishes_empty_rows_from_empty_labelsets() {
        for count in [0, 1] {
            for cancelled in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let expression = fixture::expression("topk by(missing)(2,m)", &account, &control);
                let rows = fixture::rows(vec![vec![]; count], &account, &control);
                let mut parameters = Parameters::new(true);
                parameters.push(2.0, &account);
                let mut plan = Plan::new(TokenKind::TOPK, parameters, &account);
                if cancelled {
                    control.cancellation.cancel();
                }
                let result = plan.prepare_current_rows(
                    rows,
                    &expression,
                    expression.root,
                    &control,
                    &account,
                );
                if cancelled && count != 0 {
                    assert_eq!(
                        result,
                        Err(EvaluationError::Interrupted(Interrupted::Cancelled))
                    );
                    assert!(plan.inputs.is_empty() && plan.bindings.is_empty());
                } else {
                    result.unwrap();
                    assert_eq!(plan.groups, count);
                    assert_eq!(plan.inputs.len(), count);
                    assert_eq!(plan.bindings.len(), count);
                }
                drop((plan, expression));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }
}
