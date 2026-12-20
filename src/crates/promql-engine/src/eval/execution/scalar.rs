// SPDX-License-Identifier: GPL-3.0-or-later
//! Scalar arithmetic over the query clock and scalar values supplied by the graph.

use super::{CompiledQuery, EvaluationScope, ExecutionError, emit_series_point};
use crate::{
    base::accounting::{AccountedVec, MemoryKind, QueryAccounting},
    base::statistics::{OwnedSamples, Phase},
    frontend::{
        ast::{Expr, NodeId, ValueType},
        token::TokenKind,
    },
    functions::float_functions::FloatFunction,
    model::result::{OutputChunk, OutputSink, OwnedValue},
    model::value::{SampleRef, SampleValueRef},
    plan::evaluator::scalar_binary,
    plan::query_preparation::Prepared,
    plan::query_scopes::{Grid, Traversal},
    storage::Control,
};

pub(super) struct ScalarPlan<'p>(Program<'p>);

enum Program<'p> {
    String(&'p [u8]),
    Numeric(NumericPlan),
}

#[derive(Clone)]
struct NumericPlan {
    instructions: AccountedVec<Instruction>,
    values: AccountedVec<Option<f64>>,
    shortcut: bool,
}

#[derive(Clone)]
pub(super) struct OperandPlan(Operand);

#[derive(Clone)]
enum Operand {
    Program(NumericPlan),
    Child { node: NodeId, current: Option<f64> },
    Sourced(NumericPlan),
}

#[derive(Clone, Copy)]
enum Instruction {
    Literal(f64),
    Source(NodeId),
    Time,
    Calendar(FloatFunction),
    Negate,
    ToScalar,
    Binary(TokenKind),
    MixedBinary {
        operator: TokenKind,
        scalar_left: bool,
        return_bool: bool,
    },
    Map {
        function: FloatFunction,
        parameters: u8,
    },
}

impl Instruction {
    fn constant_parameter(self) -> bool {
        use TokenKind::*;
        // Fold operations with no source effects or runtime errors; arithmetic polls at preparation.
        match self {
            Self::Literal(_)
            | Self::Negate
            | Self::ToScalar
            | Self::Binary(ADD | SUB | MUL | DIV | MOD | POW | ATAN2 | MIN | MAX) => true,
            Self::Binary(operator) => operator.is_comparison(),
            _ => false,
        }
    }

    fn inputs(self) -> usize {
        match self {
            Self::Literal(_) | Self::Source(_) | Self::Time | Self::Calendar(_) => 0,
            Self::Negate | Self::ToScalar => 1,
            Self::Binary(_) | Self::MixedBinary { .. } => 2,
            Self::Map { parameters, .. } => usize::from(parameters) + 1,
        }
    }

    fn operand_safe(self) -> bool {
        use TokenKind::*;
        match self {
            Self::Literal(_) | Self::Source(_) | Self::Time | Self::Negate | Self::ToScalar => true,
            Self::Binary(operator) => {
                !matches!(operator, TRIM_LOWER | TRIM_UPPER)
                    && (arithmetic(operator)
                        || operator.is_comparison()
                        || matches!(operator, MIN | MAX))
            }
            _ => false,
        }
    }

    fn evaluate(
        self,
        values: &mut Values<'_>,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<f64>, ExecutionError> {
        Ok(match self {
            Self::Literal(value) => Some(value),
            Self::Source(_) => unreachable!("source instructions suspend the scalar program"),
            Self::Time => Some(time_ms as f64 / 1000.0),
            Self::Calendar(function) => Some(function.at_time(time_ms).expect("calendar function")),
            Self::Negate => values.pop().map(crate::support::numerical::source_neg),
            // Go's math.NaN() supplies the value when scalar() finds no float.
            Self::ToScalar => Some(
                values
                    .pop()
                    .unwrap_or(f64::from_bits(0x7ff8_0000_0000_0001)),
            ),
            Self::Binary(operator) => {
                let right = values.pop_scalar();
                let left = values.pop_scalar();
                Some(scalar_binary(operator, left, right, control, account)?)
            }
            Self::MixedBinary {
                operator,
                scalar_left,
                return_bool,
            } => {
                let right = values.pop();
                let left = values.pop();
                let (scalar, vector) = if scalar_left {
                    (left, right)
                } else {
                    (right, left)
                };
                let scalar = scalar.expect("typed scalar operand");
                if let Some(vector) = vector {
                    let pair = crate::functions::binary::value::evaluate_scalar(
                        operator,
                        scalar,
                        scalar_left,
                        return_bool,
                        OwnedValue::Float(vector),
                        control,
                        account,
                    )?;
                    pair.value.map(|value| match value {
                        OwnedValue::Float(value) => value,
                        _ => unreachable!("float operands produce a float"),
                    })
                } else {
                    None
                }
            }
            Self::Map {
                function,
                parameters,
            } => {
                let mut limits = FloatFunction::DEFAULT_PARAMETERS;
                for parameter in limits[..usize::from(parameters)].iter_mut().rev() {
                    *parameter = values.pop_scalar();
                }
                values.pop().and_then(|value| function.apply(value, limits))
            }
        })
    }
}

// Each value is either a scalar or the optional float of a single empty-label vector.
struct Values<'a> {
    stack: &'a mut AccountedVec<Option<f64>>,
    samples: Option<OwnedSamples>,
}

impl Values<'_> {
    fn push(&mut self, value: Option<f64>) {
        if value.is_some() {
            self.samples.as_mut().expect("active value stack").add(1);
        }
        self.stack.push(value);
    }

    fn pop(&mut self) -> Option<f64> {
        let value = self.stack.pop().expect("prepared operand");
        if value.is_some() {
            let samples = self.samples.as_mut().expect("active value stack");
            samples.resize(samples.units() - 1);
        }
        value
    }

    fn pop_scalar(&mut self) -> f64 {
        self.pop().expect("typed scalar operand")
    }
}

impl Drop for Values<'_> {
    fn drop(&mut self) {
        if self.samples.is_some() {
            self.stack.clear();
        }
    }
}

enum Task {
    Visit(NodeId),
    Apply(Instruction),
}

#[derive(Clone, Copy, PartialEq)]
enum Preparation {
    Expression,
    ConstantParameter,
    GraphOperand,
}

impl<'p> ScalarPlan<'p> {
    pub(super) fn prepare(
        compiled: &'p CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        Self::prepare_node(
            compiled,
            prepared,
            compiled.expression.root,
            Preparation::Expression,
            control,
            account,
        )
    }

    fn prepare_node(
        compiled: &'p CompiledQuery,
        prepared: &Prepared<'_>,
        root: NodeId,
        mode: Preparation,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        use TokenKind::*;
        let expression = &compiled.expression;
        let arena = &expression.arena;
        if arena[root].value_type == ValueType::String {
            let inner = arena.unparenthesized(root, control, account)?;
            let Expr::String(value) = &arena[inner].expression else {
                return Ok(None);
            };
            return Ok(Some(Self(Program::String(value))));
        }
        if !matches!(
            arena[root].value_type,
            ValueType::Scalar | ValueType::Vector
        ) {
            return Ok(None);
        }
        let grid = Grid::from(prepared.evaluator_header());
        // Backward multi-step grids need the source's materialized argument capacity checks.
        if grid.interval_ms < 0 && grid.start_ms < grid.end_ms {
            return Ok(None);
        }
        let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
        let mut instructions = AccountedVec::new(account, MemoryKind::Workspace);
        let mut slots = 0;
        let mut max_slots = 0;
        tasks.push(Task::Visit(root));
        while let Some(task) = tasks.pop() {
            control.check()?;
            account.work(1);
            let node = match task {
                Task::Visit(node) => node,
                Task::Apply(instruction) => {
                    slots = slots - instruction.inputs() + 1;
                    max_slots = max_slots.max(slots);
                    instructions.push(instruction);
                    continue;
                }
            };
            // A wrapped reverse interval cannot complete an invariant replay on its first tick.
            if grid.interval_ms < 0
                && grid.start_ms == grid.end_ms
                && prepared.flags().boundaries[node.0]
            {
                return Ok(None);
            }
            let value = &arena[node].expression;
            let operation = match value {
                Expr::Number { value, .. } => Some(Instruction::Literal(*value)),
                Expr::Paren(_) | Expr::Unary { operator: ADD, .. } => None,
                Expr::Unary { operator: SUB, .. } => Some(Instruction::Negate),
                Expr::Binary {
                    operator,
                    left,
                    right,
                    return_bool,
                    ..
                } => match (arena[*left].value_type, arena[*right].value_type) {
                    (ValueType::Scalar, ValueType::Scalar)
                        if arithmetic(*operator)
                            || *return_bool && operator.is_comparison()
                            || matches!(operator, TRIM_LOWER | TRIM_UPPER) =>
                    {
                        Some(Instruction::Binary(*operator))
                    }
                    (ValueType::Scalar, ValueType::Vector)
                    | (ValueType::Vector, ValueType::Scalar)
                        if arithmetic(*operator) || operator.is_comparison() =>
                    {
                        Some(Instruction::MixedBinary {
                            operator: *operator,
                            scalar_left: arena[*left].value_type == ValueType::Scalar,
                            return_bool: *return_bool,
                        })
                    }
                    _ => return Ok(None),
                },
                Expr::Call {
                    function: Some(function),
                    arguments,
                } => match function.name {
                    "vector" => None,
                    "scalar" => {
                        let child = arena.unparenthesized(arguments[0], control, account)?;
                        if mode == Preparation::GraphOperand
                            && !matches!(&arena[child].expression, Expr::Call { function: Some(f), .. }
                                if f.name == "vector")
                        {
                            // Only vector(scalar) guarantees one float without evaluating a vector.
                            tasks.push(Task::Apply(Instruction::Source(node)));
                            continue;
                        }
                        Some(Instruction::ToScalar)
                    }
                    "time" => Some(Instruction::Time),
                    "pi" => Some(Instruction::Literal(std::f64::consts::PI)),
                    "start" | "end" | "range" | "step" => Some(Instruction::Literal(
                        prepared
                            .context
                            .scalar(function.name)
                            .expect("context function"),
                    )),
                    "min_of" => Some(Instruction::Binary(MIN)),
                    "max_of" => Some(Instruction::Binary(MAX)),
                    name => {
                        let Some(function) = FloatFunction::parse(name) else {
                            return Ok(None);
                        };
                        match arguments.len() {
                            0 if matches!(function, FloatFunction::Calendar(_)) => {
                                Some(Instruction::Calendar(function))
                            }
                            count @ 1..=3 => Some(Instruction::Map {
                                function,
                                parameters: (count - 1) as u8,
                            }),
                            _ => return Ok(None),
                        }
                    }
                },
                _ => return Ok(None),
            };
            if let Some(operation) = operation {
                if mode == Preparation::ConstantParameter && !operation.constant_parameter() {
                    return Ok(None);
                }
                tasks.push(Task::Apply(operation));
            }
            for child in value.children().rev() {
                control.check()?;
                account.work(1);
                let child = prepared
                    .preprocessing
                    .child(expression, node, child, control, account)?;
                tasks.push(Task::Visit(child));
            }
        }
        debug_assert_eq!(slots, 1);
        control.check()?;
        let mut values = AccountedVec::new(account, MemoryKind::Workspace);
        values.reserve(max_slots);
        Ok(Some(Self(Program::Numeric(NumericPlan {
            instructions,
            values,
            shortcut: !prepared.flags().boundaries[root.0],
        }))))
    }

    pub(super) fn run<S: OutputSink>(
        &mut self,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        let prepared = scope.prepared;
        let clock = prepared.evaluator_header();
        if prepared.activate(clock, control, account)?.is_none() {
            return Ok(());
        }
        let plan = match &mut self.0 {
            Program::Numeric(plan) => plan,
            Program::String(value) => {
                sink.chunk_checked(
                    OutputChunk::String {
                        time_ms: clock.start_ms,
                        value,
                    },
                    control,
                    account,
                )
                .map_err(|error| ExecutionError::output(error, account))?;
                account.output(1);
                return Ok(());
            }
        };
        let mut traversal = Traversal::new(clock.into(), plan.shortcut);
        while let Some((time_ms, _)) = traversal.current() {
            let values = {
                let _inner = account.phase(Phase::Inner);
                plan.evaluate(time_ms, control, account)?
            };
            if let Some(value) = values.stack[0] {
                match clock.value_type {
                    ValueType::Scalar => sink
                        .chunk_checked(OutputChunk::Scalar { time_ms, value }, control, account)
                        .map_err(|error| ExecutionError::output(error, account))?,
                    _ => emit_series_point(
                        sink,
                        0,
                        &[],
                        SampleRef {
                            time_ms,
                            start_time_ms: 0,
                            value: SampleValueRef::Float(value),
                        },
                        control,
                        account,
                    )?,
                }
                account.output(1);
            }
            traversal.advance();
        }
        Ok(())
    }
}

impl NumericPlan {
    fn evaluate(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Values<'_>, ExecutionError> {
        let mut values = Values {
            stack: &mut self.values,
            samples: Some(OwnedSamples::new(account, 0)),
        };
        control.check()?;
        if Self::segment(
            &self.instructions,
            0,
            &mut values,
            time_ms,
            control,
            account,
        )?
        .is_some()
        {
            return Err(ExecutionError::Internal);
        }
        Ok(values)
    }

    fn segment(
        instructions: &[Instruction],
        start: usize,
        values: &mut Values<'_>,
        time: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(NodeId, usize)>, ExecutionError> {
        for (index, &instruction) in instructions.iter().enumerate().skip(start) {
            control.check()?;
            account.work(1);
            if let Instruction::Source(ast) = instruction {
                return Ok(Some((ast, index + 1)));
            }
            let value = instruction.evaluate(values, time, control, account)?;
            values.push(value);
        }
        Ok(None)
    }
}

/// Prepare a tick-varying scalar operand with no effects or runtime failures.
pub(super) fn operand(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<OperandPlan>, ExecutionError> {
    if query.expression.arena[node].value_type != ValueType::Scalar
        || prepared.flags().invariants[node.0]
    {
        return Ok(None);
    }
    Ok(
        OperandPlan::prepare(query, prepared, node, control, account)?.filter(|operand| {
            matches!(&operand.0, Operand::Program(program)
                if program.instructions.iter().copied().all(Instruction::operand_safe))
        }),
    )
}

pub(super) enum BindingCursor {
    Single,
    Program {
        instruction: usize,
        samples: OwnedSamples,
    },
}

impl OperandPlan {
    pub(super) fn sourced(&self) -> bool {
        !matches!(self.0, Operand::Program(_))
    }

    pub(super) fn sources(&self) -> impl Iterator<Item = NodeId> + '_ {
        let (single, instructions) = match &self.0 {
            Operand::Child { node, .. } => (Some(*node), &[][..]),
            Operand::Sourced(program) => (None, &program.instructions[..]),
            Operand::Program(_) => (None, &[][..]),
        };
        single
            .into_iter()
            .chain(instructions.iter().filter_map(|op| match op {
                Instruction::Source(node) => Some(*node),
                _ => None,
            }))
    }

    pub(super) fn advance_binding(
        &mut self,
        time: i64,
        resume: Option<(BindingCursor, f64)>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(NodeId, BindingCursor)>, ExecutionError> {
        match &mut self.0 {
            Operand::Program(_) => Ok(None),
            Operand::Child { node, current } => {
                if let Some((BindingCursor::Single, value)) = resume {
                    *current = Some(value);
                    Ok(None)
                } else {
                    Ok(Some((*node, BindingCursor::Single)))
                }
            }
            Operand::Sourced(program) => {
                let (start, samples, value) = match resume {
                    Some((
                        BindingCursor::Program {
                            instruction,
                            samples,
                        },
                        value,
                    )) => (instruction, samples, Some(value)),
                    None => {
                        program.values.clear();
                        control.check()?;
                        (0, OwnedSamples::new(account, 0), None)
                    }
                    _ => unreachable!("sourced scalar program"),
                };
                let mut values = Values {
                    stack: &mut program.values,
                    samples: Some(samples),
                };
                if let Some(value) = value {
                    values.push(Some(value));
                }
                if let Some((ast, instruction)) = NumericPlan::segment(
                    &program.instructions,
                    start,
                    &mut values,
                    time,
                    control,
                    account,
                )? {
                    let samples = values.samples.take().expect("suspended value stack");
                    return Ok(Some((
                        ast,
                        BindingCursor::Program {
                            instruction,
                            samples,
                        },
                    )));
                }
                let result = values.stack[0];
                drop(values);
                program.values.push(result);
                Ok(None)
            }
        }
    }

    pub(super) fn prepare(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        Ok(
            match ScalarPlan::prepare_node(
                query,
                prepared,
                node,
                Preparation::Expression,
                control,
                account,
            )? {
                Some(ScalarPlan(Program::Numeric(plan))) => Some(Self(Operand::Program(plan))),
                _ => None,
            },
        )
    }

    pub(super) fn evaluate(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<f64, ExecutionError> {
        match &mut self.0 {
            Operand::Child { current, .. } => current.ok_or(ExecutionError::Internal),
            Operand::Sourced(program) => program
                .values
                .first()
                .copied()
                .flatten()
                .ok_or(ExecutionError::Internal),
            Operand::Program(program) => {
                let values = program.evaluate(time_ms, control, account)?;
                Ok(values.stack[0].expect("total scalar operand"))
            }
        }
    }
}

/// Only graph consumers can request an independent vector on the current tick.
pub(super) fn graph_operand(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<OperandPlan>, ExecutionError> {
    prepare_graph_number(query, prepared, node, true, control, account)
}

/// An argument owns its fallible program so its error occurs in AST argument order.
/// The graph node executing that program resolves only its children.
pub(super) fn prepare_graph_number(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    argument: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<OperandPlan>, ExecutionError> {
    if query.expression.arena[node].value_type != ValueType::Scalar {
        return Ok(None);
    }
    let Some(ScalarPlan(Program::Numeric(program))) = ScalarPlan::prepare_node(
        query,
        prepared,
        node,
        Preparation::GraphOperand,
        control,
        account,
    )?
    else {
        return Ok(None);
    };
    let mut fallible = false;
    for instruction in &*program.instructions {
        if matches!(
            instruction,
            Instruction::Binary(TokenKind::TRIM_LOWER | TokenKind::TRIM_UPPER)
        ) {
            fallible = true;
        } else if !instruction.operand_safe() {
            return Ok(None);
        }
    }
    if argument && fallible {
        return Ok(Some(OperandPlan(Operand::Child {
            node,
            current: None,
        })));
    }
    let operand = match &program.instructions[..] {
        [Instruction::Source(node)] => Operand::Child {
            node: *node,
            current: None,
        },
        ops if ops.iter().any(|op| matches!(op, Instruction::Source(_))) => {
            Operand::Sourced(program)
        }
        _ if fallible || !prepared.flags().invariants[node.0] => Operand::Program(program),
        _ => return Ok(None),
    };
    Ok(Some(OperandPlan(operand)))
}

/// Read a scalar argument whose value is independent of every series and evaluation tick.
pub(super) fn parameter(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<f64>, ExecutionError> {
    let source = &query.expression.arena[node];
    if let Expr::Number { value, .. } = source.expression {
        return Ok(Some(value));
    }
    if source.value_type != ValueType::Scalar || !prepared.flags().invariants[node.0] {
        return Ok(None);
    }
    let Some(ScalarPlan(Program::Numeric(mut plan))) = ScalarPlan::prepare_node(
        query,
        prepared,
        node,
        Preparation::ConstantParameter,
        control,
        account,
    )?
    else {
        return Ok(None);
    };
    let values = plan.evaluate(prepared.evaluator_header().start_ms, control, account)?;
    Ok(values.stack[0])
}

fn arithmetic(operator: TokenKind) -> bool {
    use TokenKind::*;
    matches!(operator, ADD | SUB | MUL | DIV | MOD | POW | ATAN2)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        eval::execution::{Engine, EngineOptions, PreciseQueryRequest, QueryRequest, Timestamp},
        frontend::ast::ParserOptions,
        model::result::{CollectedResult, ResultSeries},
        plan::query_time::Request,
        testing::test_storage::FixtureProvider,
    };
    use std::sync::atomic::Ordering;

    fn compile(expression: &str, control: &Control) -> CompiledQuery {
        Engine::default()
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    parser: ParserOptions {
                        experimental_functions: true,
                        ..ParserOptions::default()
                    },
                    ..EngineOptions::default()
                },
                control,
            )
            .unwrap()
    }

    fn collect(expression: &str, request: impl Into<Request>) -> CollectedResult {
        let provider = FixtureProvider::new(4, 1, 1);
        let control = Control::default();
        let query = compile(expression, &control);
        let report = query.collect_request_reported_in(
            &provider,
            request.into(),
            &control,
            &query.execution_accounting(),
        );
        provider.assert_closed();
        assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 1);
        assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 0);
        assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
        assert_eq!(report.observations.samples_fetched, 0);
        assert_eq!(report.observations.statistics.samples.samples_read, 0);
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            0
        );
        assert!(report.annotations.is_empty());
        report.result.unwrap()
    }

    fn floats(row: &ResultSeries) -> Vec<(i64, u64)> {
        assert!(row.labels.0.is_empty());
        row.points
            .iter()
            .map(|point| {
                let OwnedValue::Float(value) = point.value else {
                    panic!("expected float")
                };
                (point.time_ms, value.to_bits())
            })
            .collect()
    }

    #[test]
    fn scalar_and_vector_conversion_preserve_signed_zero_and_empty_values() {
        let instant = QueryRequest::Instant { time_ms: 1250 };
        for (expression, bits) in [
            ("scalar(vector(-(0)))", (-0.0_f64).to_bits()),
            ("scalar(vector(-0) > 0)", 0x7ff8_0000_0000_0001),
            ("scalar(clamp(vector(1),2,1))", 0x7ff8_0000_0000_0001),
            ("scalar(1 > bool vector(2))", 0.0_f64.to_bits()),
            ("scalar(1 <= vector(2))", 2.0_f64.to_bits()),
            ("scalar(round(vector(2.5), 2))", 2.0_f64.to_bits()),
            ("min_of(+2, pi())", 2.0_f64.to_bits()),
        ] {
            let result = collect(expression, instant);
            assert_eq!(result.header.value_type, ValueType::Scalar);
            let (time, value) = result.scalar.unwrap();
            assert_eq!((time, value.to_bits()), (1250, bits), "{expression}");
            assert!(result.series.is_empty());
        }
        let result = collect("vector(-0) > 0", instant);
        assert_eq!(result.header.value_type, ValueType::Vector);
        assert!(result.series.is_empty());
        let result = collect(r#"("a\x00b")"#, instant);
        let (time, value) = result.string.unwrap();
        assert_eq!((time, &value[..]), (1250, &b"a\0b"[..]));
    }

    #[test]
    fn scalar_range_and_instant_vector_keep_typed_timestamps() {
        let range = QueryRequest::Range {
            start_ms: 950,
            end_ms: 1250,
            step_ms: 150,
        };
        let result = collect("time()", range);
        assert_eq!(result.header.value_type, ValueType::Matrix);
        assert!(result.scalar.is_none());
        assert_eq!(result.series.len(), 1);
        assert_eq!(
            floats(&result.series[0]),
            [
                (950, 0.95_f64.to_bits()),
                (1100, 1.1_f64.to_bits()),
                (1250, 1.25_f64.to_bits())
            ]
        );
        let result = collect("minute()", QueryRequest::Instant { time_ms: -59_999 });
        assert_eq!(result.header.value_type, ValueType::Vector);
        assert_eq!(floats(&result.series[0]), [(-59_999, 59.0_f64.to_bits())]);
        let result = collect("clamp(vector(time()), time(), 1.1)", range);
        assert_eq!(result.series.len(), 1);
        assert_eq!(
            floats(&result.series[0]),
            [(950, 0.95_f64.to_bits()), (1100, 1.1_f64.to_bits())]
        );
    }

    #[test]
    fn precise_and_wrapped_requests_keep_context_distinct_from_the_evaluator_clock() {
        let precise = PreciseQueryRequest::Range {
            start: Timestamp::from_unix_parts(0, -1),
            end: Timestamp::from_unix_parts(0, 1_000_001),
            interval_ns: 1_000_001,
            lookback_ns: 0,
        };
        for (expression, expected) in [
            ("start()", -0.001_f64),
            ("end()", 0.001),
            ("step()", 0.001000001),
            ("range()", 0.001000002),
        ] {
            let result = collect(expression, precise);
            assert_eq!(
                floats(&result.series[0]),
                [(0, expected.to_bits()), (1, expected.to_bits())],
                "{expression}"
            );
        }
        let instant = QueryRequest::Instant {
            time_ms: i64::MAX - 1000,
        };
        let QueryRequest::Instant { time_ms } = instant else {
            unreachable!()
        };
        let tick = time_ms.wrapping_mul(1_000_000) / 1_000_000;
        assert_eq!(
            collect("time()", instant).scalar,
            Some((tick, tick as f64 / 1000.0))
        );
        assert_eq!(
            collect("start()", instant).scalar,
            Some((tick, time_ms as f64 / 1000.0))
        );
        for step_ms in [1_i64 << 58, i64::MAX] {
            let result = collect(
                "vector(time())",
                QueryRequest::Range {
                    start_ms: 0,
                    end_ms: 0,
                    step_ms,
                },
            );
            let wrapped_instant = step_ms == 1_i64 << 58;
            assert_eq!(
                result.header.value_type,
                if wrapped_instant {
                    ValueType::Vector
                } else {
                    ValueType::Matrix
                }
            );
            assert_eq!(result.header.step_ms, if wrapped_instant { 0 } else { -1 });
            assert_eq!(floats(&result.series[0]), [(0, 0)]);
        }
        let result = collect(
            "time()",
            QueryRequest::Range {
                start_ms: 9_223_372_036_854,
                end_ms: 9_223_372_036_855,
                step_ms: 1_i64 << 58,
            },
        );
        assert!(result.header.end_ms < result.header.start_ms);
        assert!(result.series.is_empty());
    }

    #[test]
    fn grid_activation_errors_close_the_provider_before_reporting() {
        let control = Control::default();
        let query = compile("1 >/ 2", &control);
        for (request, expected) in [
            (
                Request::from(QueryRequest::Instant { time_ms: 0 }),
                b"operator \">/\" not allowed for Scalar operations".as_slice(),
            ),
            (
                Request::from(PreciseQueryRequest::Range {
                    start: Timestamp::from_unix_parts(0, 0),
                    end: Timestamp::from_unix_parts(0, 999_999),
                    interval_ns: 999_999,
                    lookback_ns: 0,
                }),
                b"unexpected error: runtime error: integer divide by zero".as_slice(),
            ),
        ] {
            let provider = FixtureProvider::new(4, 1, 1);
            let report = query.collect_request_reported_in(
                &provider,
                request,
                &control,
                &query.execution_accounting(),
            );
            let error = report.result.unwrap_err();
            assert!(matches!(
                &error,
                ExecutionError::Evaluation(crate::plan::evaluator::EvaluationError::Runtime(message)
                    | crate::plan::evaluator::EvaluationError::WrappedRuntime(message))
                if &message[..] == expected
            ));
            provider.assert_closed();
            assert_eq!(provider.counts.scopes_opened.load(Ordering::Relaxed), 1);
            assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 0);
            assert_eq!(report.observations.output_samples, 0);
        }
    }
}
