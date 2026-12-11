// SPDX-License-Identifier: GPL-3.0-or-later
// Request preparation derives from pinned PromQL durationVisitor/context folding; see NOTICE.
use crate::{
    accounting::{AccountedVec, MemoryKind, QueryAccounting},
    evaluator::EvaluationError,
    frontend::{
        ast::{Expr, NodeId, ParsedExpression, SelectorModifiers, ValueType},
        number, token as tokens,
    },
    numerical,
    query_time::Timing,
    result::OutputHeader,
    storage::{Control, Interrupted},
};
use std::fmt::Write;
use tokens::TokenKind;

#[derive(Clone, Copy, Debug)]
pub(crate) struct QueryContext {
    pub(crate) start_ms: i64,
    pub(crate) end_ms: i64,
    step_ns: i64,
    range_ns: i64,
    same_time: bool,
}
impl QueryContext {
    fn timing(timing: Timing) -> Self {
        Self {
            start_ms: timing.start_ms,
            end_ms: timing.end_ms,
            step_ns: timing.interval_ns,
            range_ns: timing.range_ns,
            same_time: timing.same_time,
        }
    }
    pub(crate) fn scalar(self, name: &str) -> Option<f64> {
        Some(match name {
            "start" => self.start_ms as f64 / 1000.0,
            "end" => self.end_ms as f64 / 1000.0,
            "range" => number::seconds(self.range_ns),
            "step" if !self.same_time => number::seconds(self.step_ns),
            "step" => 0.0,
            _ => return None,
        })
    }
}

const RANGE_SLOT: usize = 0;
const STEP_SLOT: usize = 1;
const OFFSET_SLOT: usize = 2;

#[derive(Clone, Copy)]
struct RootClock {
    duration_ns: i64,
    instant: bool,
}
impl RootClock {
    fn timing(timing: Timing) -> Self {
        let duration_ns = timing.interval_ns;
        Self {
            duration_ns,
            instant: timing.same_time && duration_ns == 0,
        }
    }
    fn statement_interval(self) -> i64 {
        self.duration_ns / 1_000_000
    }
    fn evaluator_interval(self) -> i64 {
        if self.instant {
            1
        } else {
            self.statement_interval()
        }
    }
}

#[derive(Clone, Copy, Default)]
pub(crate) struct SelectorReference {
    pub(crate) timestamp_ms: Option<i64>,
    pub(crate) offset_ns: i64,
}
impl SelectorReference {
    fn equal(self, other: Self) -> bool {
        match (self.timestamp_ms, other.timestamp_ms) {
            (None, None) => self.offset_ns / 1_000_000 == other.offset_ns / 1_000_000,
            (Some(left), Some(right)) => {
                left.wrapping_sub(self.offset_ns / 1_000_000)
                    == right.wrapping_sub(other.offset_ns / 1_000_000)
            }
            _ => false,
        }
    }
}

pub(crate) struct Prepared<'p> {
    pub(crate) preprocessing: &'p crate::evaluator_order::Preprocessing,
    pub(crate) context: QueryContext,
    pub(crate) header: OutputHeader,
    clock: RootClock,
    lookback_ns: Option<i64>,
    durations: Option<AccountedVec<[i64; 3]>>,
    request_flags: Option<crate::evaluator_order::EvaluationFlags>,
    pub(crate) scopes: Option<crate::query_scopes::Scopes>,
    pub(crate) range_folds: crate::range_cache::Folds,
}
impl<'p> Prepared<'p> {
    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn new(
        expression: &ParsedExpression,
        preprocessing: &'p crate::evaluator_order::Preprocessing,
        header: OutputHeader,
        no_step_interval_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, EvaluationError> {
        Self::with_timing(
            expression,
            preprocessing,
            header,
            Timing::milliseconds(header),
            no_step_interval_ms,
            control,
            account,
        )
    }
    pub(crate) fn lookback_ns(&self, fallback_ms: i64) -> i64 {
        self.lookback_ns
            .unwrap_or_else(|| fallback_ms.wrapping_mul(1_000_000))
    }
    pub(crate) fn lookback_ms(&self, fallback_ms: i64) -> i64 {
        self.lookback_ns.map_or(fallback_ms, |ns| ns / 1_000_000)
    }
    pub(crate) fn with_timing(
        expression: &ParsedExpression,
        preprocessing: &'p crate::evaluator_order::Preprocessing,
        header: OutputHeader,
        timing: Timing,
        no_step_interval_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, EvaluationError> {
        let context = QueryContext::timing(timing);
        let clock = RootClock::timing(timing);
        // Evaluation uses the nanosecond clock; preprocessing retains Unix milliseconds.
        let header = OutputHeader {
            start_ms: timing.evaluator_start_ms,
            end_ms: timing.evaluator_end_ms,
            step_ms: clock.statement_interval(),
            value_type: if clock.instant {
                expression.arena[expression.root].value_type
            } else {
                header.value_type
            },
        };
        let mut needed = false;
        let mut has_info = false;
        for (index, node) in expression.arena.nodes.iter().enumerate() {
            control.check()?;
            account.work(1);
            has_info |= preprocessing.visited[index]
                && matches!(&node.expression, Expr::Call { function: Some(function), .. }
                    if function.name == "info");
            needed |= match &node.expression {
                Expr::Selector(selector) => selector.modifiers.original_offset_expression.is_some(),
                Expr::Matrix {
                    range_expression, ..
                } => range_expression.is_some(),
                Expr::Subquery {
                    range_expression,
                    step_expression,
                    modifiers,
                    ..
                } => {
                    range_expression.is_some()
                        || step_expression.is_some()
                        || modifiers.original_offset_expression.is_some()
                }
                _ => false,
            };
        }
        let durations = if needed {
            let mut durations = AccountedVec::new(account, MemoryKind::Workspace);
            for node in &expression.arena.nodes {
                control.check()?;
                account.work(1);
                durations.push(match &node.expression {
                    Expr::Selector(selector) => [0, 0, selector.modifiers.original_offset],
                    Expr::Matrix { range, .. } => [*range, 0, 0],
                    Expr::Subquery {
                        range,
                        step,
                        modifiers,
                        ..
                    } => [*range, *step, modifiers.original_offset],
                    _ => [0; 3],
                });
            }
            let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
            tasks.push(expression.root);
            while let Some(node) = tasks.pop() {
                control.check()?;
                account.work(1);
                let value = &expression.arena[node].expression;
                match value {
                    Expr::Selector(selector) => {
                        if let Some(offset) = selector.modifiers.original_offset_expression {
                            durations[node.0][OFFSET_SLOT] =
                                duration(expression, offset, true, context, control, account)?;
                        }
                    }
                    Expr::Matrix {
                        range_expression: Some(range),
                        ..
                    } => {
                        durations[node.0][RANGE_SLOT] =
                            duration(expression, *range, false, context, control, account)?;
                    }
                    Expr::Subquery {
                        range_expression,
                        step_expression,
                        modifiers,
                        ..
                    } => {
                        if let Some(offset) = modifiers.original_offset_expression {
                            durations[node.0][OFFSET_SLOT] =
                                duration(expression, offset, true, context, control, account)?;
                        }
                        if let Some(step) = step_expression {
                            durations[node.0][STEP_SLOT] =
                                duration(expression, *step, false, context, control, account)?;
                        }
                        if let Some(range) = range_expression {
                            durations[node.0][RANGE_SLOT] =
                                duration(expression, *range, false, context, control, account)?;
                        }
                    }
                    _ => (),
                }
                for child in value.children().rev() {
                    control.check()?;
                    account.work(1);
                    tasks.push(child);
                }
            }
            Some(durations)
        } else {
            None
        };
        let mut result = Self {
            preprocessing,
            context,
            header,
            clock,
            lookback_ns: timing.lookback_ns,
            durations,
            request_flags: None,
            scopes: None,
            range_folds: crate::range_cache::Folds::new(account),
        };
        if has_info {
            result.request_flags = Some(crate::evaluator_order::evaluation_flags(
                expression,
                MemoryKind::Workspace,
                control,
                account,
                None,
                |root| {
                    result
                        .info_reference_details(expression, root, control, account)
                        .map(|(_, uniform)| uniform)
                },
            )?);
        }
        result.scopes = Some(crate::query_scopes::Scopes::new(
            expression,
            &result,
            no_step_interval_ms,
            control,
            account,
        )?);
        Ok(result)
    }

    pub(crate) fn statement_interval(&self) -> i64 {
        self.clock.statement_interval()
    }

    pub(crate) fn evaluator_header(&self) -> OutputHeader {
        OutputHeader {
            step_ms: self.clock.evaluator_interval(),
            ..self.header
        }
    }

    pub(crate) fn activate(
        &self,
        header: OutputHeader,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<i64>, EvaluationError> {
        control.check()?;
        account.work(1);
        if header.end_ms < header.start_ms {
            return Ok(None);
        }
        crate::query_scopes::Grid::from(header)
            .steps()
            .map(Some)
            .map_err(|fault| self.grid_error(fault, control, account))
    }

    fn grid_error(
        &self,
        fault: crate::query_scopes::GridFault,
        control: &Control,
        account: &QueryAccounting,
    ) -> EvaluationError {
        let mut message = AccountedVec::new(account, MemoryKind::Workspace);
        match crate::result::append_bytes_checked(&mut message, fault.message(), account, control) {
            Ok(()) => EvaluationError::WrappedRuntime(message),
            Err(error) => error.into(),
        }
    }
    pub(crate) fn flags(&self) -> &crate::evaluator_order::EvaluationFlags {
        self.request_flags
            .as_ref()
            .unwrap_or(&self.preprocessing.flags)
    }
    pub(crate) fn range(&self, node: NodeId, value: i64) -> i64 {
        self.durations
            .as_ref()
            .map_or(value, |values| values[node.0][RANGE_SLOT])
    }
    pub(crate) fn offset(&self, node: NodeId, value: i64) -> i64 {
        self.durations
            .as_ref()
            .map_or(value, |values| values[node.0][OFFSET_SLOT])
    }
    pub(crate) fn step(&self, node: NodeId, value: i64) -> i64 {
        self.durations
            .as_ref()
            .map_or(value, |values| values[node.0][STEP_SLOT])
    }
    pub(crate) fn timestamp(&self, node: NodeId, modifiers: &SelectorModifiers) -> Option<i64> {
        modifiers
            .timestamp
            .or(if self.preprocessing.visited[node.0] {
                match modifiers.start_or_end {
                    Some(TokenKind::START) => Some(self.context.start_ms),
                    Some(TokenKind::END) => Some(self.context.end_ms),
                    _ => None,
                }
            } else {
                None
            })
    }

    pub(crate) fn adjusted_offset(
        &self,
        node: NodeId,
        modifiers: &SelectorModifiers,
        scope_start_ms: i64,
    ) -> i64 {
        if let Some(scopes) = &self.scopes {
            return scopes.offset(node);
        }
        let offset = self.offset(node, modifiers.original_offset);
        if let Some(timestamp) = self.timestamp(node, modifiers) {
            offset.wrapping_add(
                scope_start_ms
                    .wrapping_sub(timestamp)
                    .wrapping_mul(1_000_000),
            )
        } else {
            offset
        }
    }

    pub(crate) fn subquery_offset(
        &self,
        node: NodeId,
        modifiers: &SelectorModifiers,
        parent_start_ms: i64,
    ) -> i64 {
        match self.timestamp(node, modifiers) {
            Some(timestamp) => self.offset(node, modifiers.original_offset).wrapping_add(
                parent_start_ms
                    .wrapping_sub(timestamp)
                    .wrapping_mul(1_000_000),
            ),
            None => self.adjusted_offset(node, modifiers, parent_start_ms),
        }
    }

    /// A fixed direct clock overrides the evaluation offset. Storage still uses the original offset.
    pub(crate) fn selector_lookup_offset(
        &self,
        node: NodeId,
        modifiers: &SelectorModifiers,
        scope_start_ms: i64,
        time_ms: i64,
        source_clock: bool,
    ) -> i64 {
        if source_clock && let Some(reference) = self.timestamp(node, modifiers) {
            time_ms.wrapping_sub(reference).wrapping_mul(1_000_000)
        } else {
            self.adjusted_offset(node, modifiers, scope_start_ms)
        }
    }

    pub(crate) fn selector_lookup_ms(
        &self,
        node: NodeId,
        modifiers: &SelectorModifiers,
        scope_start_ms: i64,
        time_ms: i64,
        source_clock: bool,
    ) -> i64 {
        let offset =
            self.selector_lookup_offset(node, modifiers, scope_start_ms, time_ms, source_clock);
        time_ms.wrapping_sub(offset / 1_000_000)
    }

    pub(crate) fn scope_header(&self, node: NodeId, fallback: OutputHeader) -> OutputHeader {
        self.scopes
            .as_ref()
            .map_or(fallback, |scopes| scopes.value(node).header(fallback))
    }

    pub(crate) fn source_header(&self, node: NodeId, fallback: OutputHeader) -> OutputHeader {
        self.scopes
            .as_ref()
            .map_or(fallback, |scopes| scopes.source(node).header(fallback))
    }

    pub(crate) fn index_error(
        &self,
        index: i64,
        length: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if index >= 0 && index < length {
            return Ok(());
        }
        control.check()?;
        let mut message = AccountedVec::new(account, MemoryKind::Workspace);
        write!(
            message,
            "unexpected error: runtime error: index out of range [{index}] with length {length}"
        )
        .expect("accounted byte formatting");
        Err(EvaluationError::WrappedRuntime(message))
    }

    pub(crate) fn statistics_index(
        &self,
        node: NodeId,
        index: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if let Some(length) = self
            .scopes
            .as_ref()
            .and_then(|scopes| scopes.tracking(node))
        {
            self.index_error(index, length, control, account)?;
        }
        Ok(())
    }

    pub(crate) fn sample_statistics_index(
        &self,
        node: NodeId,
        index: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        // The invariant's inner evaluator has disabled step tracking.
        if !self.flags().boundaries[node.0] {
            self.statistics_index(node, index, control, account)?;
        }
        Ok(())
    }

    pub(crate) fn sample_statistics_time(
        &self,
        node: NodeId,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if self.flags().boundaries[node.0]
            || self
                .scopes
                .as_ref()
                .and_then(|scopes| scopes.tracking(node))
                .is_none()
        {
            return Ok(());
        }
        let grid = self
            .scopes
            .as_ref()
            .expect("prepared statistics scope")
            .value(node);
        let index =
            crate::query_scopes::quotient(time_ms.wrapping_sub(grid.start_ms), grid.interval_ms)
                .map_err(|fault| self.grid_error(fault, control, account))?;
        self.statistics_index(node, index, control, account)
    }

    pub(crate) fn slice_capacity(
        &self,
        capacity: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if capacity < 0 {
            return Err(self.grid_error(
                crate::query_scopes::GridFault::NegativeCapacity,
                control,
                account,
            ));
        }
        Ok(())
    }

    pub(crate) fn subquery_scope(
        &self,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<crate::query_scopes::Grid, EvaluationError> {
        match self
            .scopes
            .as_ref()
            .expect("prepared subquery scopes")
            .child(node)
        {
            Ok(grid) => Ok(grid),
            Err(fault) => Err(self.grid_error(fault, control, account)),
        }
    }

    pub(crate) fn info_reference(
        &self,
        expression: &ParsedExpression,
        root: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<SelectorReference, Interrupted> {
        let (reference, uniform) =
            self.info_reference_details(expression, root, control, account)?;
        Ok(if uniform {
            reference
        } else {
            SelectorReference::default()
        })
    }

    // Scalar paths and selector-free vector branches must not supply an info-series reference.
    fn info_reference_details(
        &self,
        expression: &ParsedExpression,
        root: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(SelectorReference, bool), Interrupted> {
        enum Task {
            Visit(NodeId, SelectorReference),
            Finish(usize, bool),
        }
        let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
        let mut values = AccountedVec::new(account, MemoryKind::Workspace);
        tasks.push(Task::Visit(root, SelectorReference::default()));
        let mut first = None::<SelectorReference>;
        let mut uniform = true;
        let mut reference_free = false;
        while let Some(task) = tasks.pop() {
            control.check()?;
            account.work(1);
            match task {
                Task::Finish(base, check_reference_free) => {
                    let mut has_selector = false;
                    while values.len() > base {
                        control.check()?;
                        account.work(1);
                        has_selector |= values.pop().unwrap();
                    }
                    reference_free |= check_reference_free && !has_selector;
                    values.push(has_selector);
                }
                Task::Visit(node, mut scope) => {
                    if !matches!(
                        expression.arena[node].value_type,
                        ValueType::Vector | ValueType::Matrix
                    ) {
                        values.push(false);
                        continue;
                    }
                    let value = &expression.arena[node].expression;
                    if let Expr::Selector(selector) = value {
                        let timestamp_ms = self.timestamp(node, &selector.modifiers);
                        let offset_ns = self.offset(node, selector.modifiers.original_offset);
                        let reference = if timestamp_ms.is_some() {
                            SelectorReference {
                                timestamp_ms,
                                offset_ns,
                            }
                        } else {
                            SelectorReference {
                                timestamp_ms: scope.timestamp_ms,
                                offset_ns: offset_ns.wrapping_add(scope.offset_ns),
                            }
                        };
                        if let Some(first) = first {
                            uniform &= first.equal(reference);
                        } else {
                            first = Some(reference);
                        }
                        values.push(true);
                        continue;
                    }
                    if let Expr::Subquery { modifiers, .. } = value {
                        let offset = self.offset(node, modifiers.original_offset);
                        scope.offset_ns = scope.offset_ns.wrapping_add(offset);
                        if let Some(timestamp) = self.timestamp(node, modifiers) {
                            scope.timestamp_ms = Some(timestamp);
                            scope.offset_ns = offset;
                        }
                    }
                    if let Expr::Call {
                        function: Some(function),
                        arguments,
                    } = value
                        && function.name == "info"
                    {
                        tasks.push(Task::Finish(values.len(), false));
                        tasks.push(Task::Visit(arguments[0], scope));
                    } else {
                        tasks.push(Task::Finish(values.len(), true));
                        for child in value.children().rev() {
                            control.check()?;
                            account.work(1);
                            tasks.push(Task::Visit(child, scope));
                        }
                    }
                }
            }
        }
        Ok((
            first.unwrap_or_default(),
            first.is_some() && uniform && !reference_free,
        ))
    }

    #[cfg(feature = "fixtures")]
    pub(crate) fn snapshot(&self, expression: &ParsedExpression) -> serde_json::Value {
        use serde_json::{Value, json};
        let span = |node: NodeId| json!({"Start": expression.arena[node].span.start, "End": expression.arena[node].span.end});
        let mut nodes = Vec::new();
        let mut tasks = vec![expression.root];
        while let Some(node) = tasks.pop() {
            let value = &expression.arena[node].expression;
            let mut row = json!({"span": span(node)});
            match value {
                Expr::Selector(selector) => {
                    row["type"] = json!("*parser.VectorSelector");
                    row["offset_ns"] = json!(self.offset(node, selector.modifiers.original_offset));
                    row["timestamp_ms"] = json!(self.timestamp(node, &selector.modifiers));
                    if let Some(duration) = selector.modifiers.original_offset_expression {
                        row["duration_span"] = span(duration);
                    }
                }
                Expr::Matrix {
                    range,
                    range_expression,
                    ..
                } => {
                    row["type"] = json!("*parser.MatrixSelector");
                    row["range_ns"] = json!(self.range(node, *range));
                    if let Some(duration) = range_expression {
                        row["duration_span"] = span(*duration);
                    }
                }
                Expr::Subquery {
                    range,
                    step,
                    range_expression,
                    step_expression,
                    modifiers,
                    ..
                } => {
                    row["type"] = json!("*parser.SubqueryExpr");
                    row["range_ns"] = json!(self.range(node, *range));
                    row["step_ns"] = json!(
                        self.durations
                            .as_ref()
                            .map_or(*step, |values| values[node.0][STEP_SLOT])
                    );
                    row["offset_ns"] = json!(self.offset(node, modifiers.original_offset));
                    row["timestamp_ms"] = json!(self.timestamp(node, modifiers));
                    for (field, child) in [
                        ("range_span", *range_expression),
                        ("step_span", *step_expression),
                        ("offset_span", modifiers.original_offset_expression),
                    ] {
                        if let Some(child) = child {
                            row[field] = span(child);
                        }
                    }
                }
                Expr::Number { value, .. } => {
                    row["type"] = json!("*parser.NumberLiteral");
                    row["number"] = json!(format!("{:016x}", value.to_bits()));
                }
                Expr::Call {
                    function: Some(function),
                    ..
                } => {
                    if let Some(value) = self.context.scalar(function.name) {
                        row["type"] = json!("*parser.NumberLiteral");
                        row["number"] = json!(format!("{:016x}", value.to_bits()));
                    }
                }
                _ => (),
            }
            if row["type"] != Value::Null {
                nodes.push(row);
            }
            tasks.extend(value.children().rev());
        }
        let boundaries = expression
            .arena
            .nodes
            .iter()
            .enumerate()
            .filter(|(index, _)| self.flags().boundaries[*index])
            .map(|(_, node)| [node.span.start, node.span.end])
            .collect::<Vec<_>>();
        json!({"nodes": nodes, "boundaries": boundaries})
    }
}

fn failure(
    expression: &ParsedExpression,
    node: NodeId,
    message: &str,
    account: &QueryAccounting,
) -> EvaluationError {
    let span = expression.arena[node].span;
    let mut output = AccountedVec::new(account, MemoryKind::Result);
    write!(output, "{}:{}: {message}", span.start, span.end).expect("byte writer");
    EvaluationError::Preparation(output)
}

fn duration(
    expression: &ParsedExpression,
    root: NodeId,
    allowed_negative: bool,
    context: QueryContext,
    control: &Control,
    account: &QueryAccounting,
) -> Result<i64, EvaluationError> {
    let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
    let mut values = AccountedVec::new(account, MemoryKind::Workspace);
    tasks.push((root, false));
    while let Some((node, finish)) = tasks.pop() {
        control.check()?;
        account.work(1);
        match &expression.arena[node].expression {
            Expr::Number { value, .. } => values.push(*value),
            Expr::Duration {
                operator,
                left,
                right,
                ..
            } => {
                if !finish {
                    tasks.push((node, true));
                    if let Some(right) = right {
                        tasks.push((*right, false));
                    }
                    if let Some(left) = left {
                        tasks.push((*left, false));
                    }
                    continue;
                }
                let rhs = right.map_or(0.0, |_| values.pop().expect("right duration"));
                let lhs = left.map_or(0.0, |_| values.pop().expect("left duration"));
                use TokenKind::*;
                let value = match operator {
                    STEP => number::seconds(context.step_ns),
                    RANGE => number::seconds(context.range_ns),
                    MIN_OF => numerical::min(lhs, rhs),
                    MAX_OF => numerical::max(lhs, rhs),
                    ADD if left.is_none() => rhs,
                    ADD => lhs + rhs,
                    SUB if left.is_none() => -rhs,
                    SUB => lhs - rhs,
                    MUL => lhs * rhs,
                    DIV | MOD if rhs == 0.0 => {
                        return Err(failure(
                            expression,
                            node,
                            if *operator == DIV {
                                "division by zero"
                            } else {
                                "modulo by zero"
                            },
                            account,
                        ));
                    }
                    DIV => lhs / rhs,
                    MOD | POW => {
                        let check = || {
                            account.work(1);
                            control.check()
                        };
                        if *operator == MOD {
                            numerical::modulo_with(lhs, rhs, check)?
                        } else {
                            numerical::pow_with(lhs, rhs, check)?
                        }
                    }
                    _ => unreachable!("validated duration operator"),
                };
                values.push(value);
            }
            _ => unreachable!("validated duration expression"),
        }
    }
    let value = values.pop().expect("duration output");
    if !value.is_finite() {
        return Err(failure(
            expression,
            root,
            "duration is NaN or infinite",
            account,
        ));
    }
    if value <= 0.0 && !allowed_negative {
        return Err(failure(
            expression,
            root,
            "duration must be greater than 0",
            account,
        ));
    }
    if number::duration_out_of_range(value) {
        return Err(failure(
            expression,
            root,
            "duration is out of range",
            account,
        ));
    }
    Ok(number::go_i64(value * 1000.0).wrapping_mul(1_000_000))
}
