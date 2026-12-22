// SPDX-License-Identifier: GPL-3.0-or-later
//! Suspend an operand at its child edge and resume it on the same query clock.
use super::*;

struct EvaluationFrame {
    node: usize,
    time: i64,
    next_child: usize,
    input: Option<Produced>,
}

enum TickAction {
    Open,
    CheckOpen(usize),
    Before {
        index: usize,
        previous: Option<(usize, usize, Option<i64>)>,
    },
    ThenOpen,
    BindOpen {
        subquery: Option<InnerStep>,
    },
    AfterOpen {
        index: usize,
        previous: Option<(usize, usize)>,
    },
    Request,
    Start,
    Bind {
        local: EvaluationFrame,
        position: usize,
        previous: Option<ScalarSource>,
    },
    BlockedArguments {
        index: usize,
        previous: Option<(usize, i64)>,
    },
    Visit(EvaluationFrame),
    Input {
        parent: EvaluationFrame,
        child: usize,
    },
    Binary {
        node: usize,
        left: Option<usize>,
        child: usize,
    },
    Subquery {
        node: usize,
        visited: Option<InnerStep>,
    },
    Complete,
}

/// What decides whether the reads of a subquery's inner step count.
#[derive(Clone, Copy)]
struct InnerStep {
    windows: Option<subquery::OuterWindows>,
    /// The outer step that evaluates the inner one, and its `QueryAccounting::reads_unused`.
    outer: i64,
    outer_unused: bool,
}

impl InnerStep {
    fn new(windows: Option<subquery::OuterWindows>, outer: i64, account: &QueryAccounting) -> Self {
        Self {
            windows,
            outer,
            outer_unused: account.reads_unused(),
        }
    }

    /// Whether the reads at `inner` do not count, below the subqueries of `stack`.
    fn unused(self, inner: i64, stack: &[TickFrame]) -> bool {
        let Some(reader) = self.windows.map(|windows| windows.reader(inner)) else {
            return self.outer_unused;
        };
        let mut reader = match reader {
            None => return true,
            Some(step) if step == self.outer => return self.outer_unused,
            Some(step) => step,
        };
        // Go gives the reads to another outer step than the one that evaluates them here: with `@`,
        // or when an operand opens before its first step.
        for frame in stack.iter().rev() {
            let (TickAction::Subquery {
                visited: Some(step),
                ..
            }
            | TickAction::BindOpen {
                subquery: Some(step),
            }) = &frame.action
            else {
                continue;
            };
            let Some(windows) = step.windows else {
                return step.outer_unused;
            };
            let Some(outer) = windows.reader(reader) else {
                return true;
            };
            reader = outer;
        }
        false
    }
}

struct ScalarSource {
    index: usize,
    child: usize,
    time: i64,
    cursor: scalar::BindingCursor,
}
pub(super) struct TickFrame {
    chain: usize,
    time: i64,
    action: TickAction,
}

impl EvaluationFrame {
    fn new(node: usize, time: i64) -> Self {
        Self {
            node,
            time,
            next_child: 0,
            input: None,
        }
    }
}

impl<'r, 'q, Q> GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    fn reduce_node(
        &mut self,
        runs: &mut Runs<'r, 'q, Q>,
        frame: EvaluationFrame,
        row: &mut Row,
    ) -> Result<Produced, ExecutionError> {
        let node = frame.node;
        let produced = Graph::evaluate_operator(
            runs,
            self.nodes,
            &mut self.states,
            self.roster,
            self.selection,
            self.membership_nodes,
            &mut self.effects,
            &mut self.bound,
            self.group_marks
                .as_deref_mut()
                .map_or(&mut [][..], |marks| &mut marks[..]),
            self.arguments.as_deref(),
            self.catalog,
            frame.node,
            frame.time,
            frame.input,
            &mut self.run,
            row,
        )?;
        Ok(self.settle(node, produced))
    }

    fn complete_tick(&mut self, time: i64, produced: Produced) -> Result<Produced, ExecutionError> {
        Graph::order_matrix(
            self.nodes,
            self.root,
            produced,
            &mut self.states,
            self.run.control,
            self.run.account,
        )?;
        if self.nodes[self.root].fixed && !self.blocked_before_input() {
            let index = (time - self.run.plan.first) / self.run.plan.schedule.step_ms;
            self.run.scope.prepared.statistics_index(
                self.nodes[self.root].ast,
                index,
                self.run.control,
                self.run.account,
            )?;
        }
        self.complete = Some(time);
        Ok(produced)
    }

    pub(super) fn dispatch(
        ctx: &Context<'r, 'q, Q>,
        initial: &mut Inputs<'r, 'q>,
        runs: &mut Runs<'r, 'q, Q>,
        mut external: Option<&mut Self>,
        root: usize,
        time: Option<i64>,
        row: &mut Row<'r>,
    ) -> Result<Option<Produced>, ExecutionError> {
        fn bind<T: ?Sized, R>(finish: impl FnOnce(&mut T) -> R, runs: &mut T) -> R {
            finish(runs)
        }
        let external_id = runs.len();
        let mut stack = external.as_mut().map_or_else(
            || AccountedVec::new(ctx.account, MemoryKind::Workspace),
            |owner| std::mem::take(&mut owner.evaluation_stack),
        );
        let mut starting = AccountedVec::new(ctx.account, MemoryKind::Workspace);
        let mut bindings = AccountedVec::new(ctx.account, MemoryKind::Workspace);
        let mut rows = AccountedVec::new(ctx.account, MemoryKind::Workspace);
        debug_assert!(stack.is_empty());
        let mut next = TickFrame {
            chain: root,
            time: time.unwrap_or_default(),
            action: if time.is_some() {
                TickAction::Request
            } else {
                TickAction::Open
            },
        };
        let mut returned = None;
        let mut opened: Option<Result<(), ExecutionError>> = None;
        loop {
            let TickFrame {
                chain,
                time: at,
                action,
            } = next;
            let frame = |action| TickFrame {
                chain,
                time: at,
                action,
            };
            let opening = matches!(
                action,
                TickAction::Open
                    | TickAction::CheckOpen(_)
                    | TickAction::Before { .. }
                    | TickAction::ThenOpen
                    | TickAction::BindOpen { .. }
                    | TickAction::AfterOpen { .. }
            );
            let step = (|| -> Result<Option<TickFrame>, ExecutionError> {
                match action {
                    TickAction::Open => {
                        if runs[chain].is_some() {
                            opened = Some(Ok(()));
                            return Ok(None);
                        }
                        let input = initial[chain].take().ok_or(ExecutionError::Internal)?;
                        stack.push(frame(TickAction::CheckOpen(input.graph.subtree_start)));
                        let args = input.graph.arguments.as_ref().map(|spec| {
                            AccountedBox::new(
                                Arguments::new(spec, ctx.account),
                                &AllocationContext::new(ctx.account, MemoryKind::Workspace),
                            )
                        });
                        let has_row = input.graph.root_plan.first <= input.graph.root_plan.last
                            && args
                                .as_ref()
                                .is_some_and(|args| args.next_open(0, true).is_some());
                        if has_row {
                            let row = Row::new(ctx.control, ctx.account);
                            row.begin()?;
                            rows.push(row);
                        }
                        starting.push((input, args, has_row));
                        return Ok(Some(frame(TickAction::Before {
                            index: 0,
                            previous: None,
                        })));
                    }
                    TickAction::Before {
                        mut index,
                        previous,
                    } => {
                        let (input, mut arguments, has_row) =
                            starting.pop().expect("opening operand");
                        let plan = &input.graph.root_plan;
                        let advance =
                            (|| -> Result<Option<(usize, usize, Option<i64>)>, ExecutionError> {
                                if let Some(args) = arguments.as_deref_mut() {
                                    if let Some((index, id, time)) = previous {
                                        if runs[id].is_some() {
                                            args.reached(index);
                                        }
                                        if let Some(time) = time {
                                            args.receive(
                                                index,
                                                time,
                                                returned.take().expect("scalar result"),
                                                plan.dynamic_smoothing(),
                                                ctx.account,
                                            )?;
                                            if plan.matrix_call == MatrixCall::RejectedModifier {
                                                let (child, operands) = child_run(runs, id);
                                                if let Some(next) = time
                                                    .checked_add(child.run.plan.schedule.step_ms)
                                                    .filter(|&t| t <= child.run.plan.last)
                                                {
                                                    return Ok(Some((index, id, Some(next))));
                                                }
                                                child.finish_operators(operands)?;
                                                child.finish_work(operands, false)?;
                                            }
                                        } else {
                                            opened.take().expect("opened scalar operand")?;
                                        }
                                    }
                                    while let Some((slot, id)) = args.next_open(index, true) {
                                        index = slot + 1;
                                        if plan.first > plan.last {
                                            return Ok(Some((slot, id, None)));
                                        }
                                        if let arguments::ScalarRead::Child(id, at) =
                                            args.read(slot, plan.first)
                                        {
                                            return Ok(Some((slot, id, Some(at))));
                                        }
                                    }
                                }
                                Ok(None)
                            })();
                        if let Ok(Some((slot, id, time))) = advance {
                            starting.push((input, arguments, has_row));
                            stack.push(frame(TickAction::Before {
                                index,
                                previous: Some((slot, id, time)),
                            }));
                            return Ok(Some(TickFrame {
                                chain: id,
                                time: time.unwrap_or_default(),
                                action: if time.is_some() {
                                    TickAction::Request
                                } else {
                                    TickAction::Open
                                },
                            }));
                        }
                        if has_row {
                            rows.pop().expect("opening row").end();
                        }
                        advance?;
                        let first = input
                            .graph
                            .binary
                            .as_ref()
                            .map(|b| b.left)
                            .or_else(|| input.graph.subquery.as_ref().map(|s| s.child));
                        let second = input.graph.binary.as_ref().map(|b| b.right);
                        // What an operand reads while it opens belongs to its first step.
                        let subquery = input.graph.subquery.as_ref().map(|spec| {
                            let step = InnerStep::new(spec.windows, plan.first, ctx.account);
                            (step, step.unused(spec.inner.start_ms, &stack))
                        });
                        let blocked = arguments
                            .as_ref()
                            .is_some_and(|args| args.blocked_before_input());
                        let finish = {
                            let nested = chain + 1 < initial.len();
                            let follows = runs.iter().any(Option::is_some);
                            Self::enter(input, ctx, arguments, nested, follows)?
                        };
                        if let Some(id) = first.filter(|_| !blocked) {
                            bindings.push(finish);
                            if let Some((_, unused)) = subquery {
                                ctx.account.set_reads_unused(unused);
                            }
                            stack.push(frame(TickAction::BindOpen {
                                subquery: subquery.map(|(step, _)| step),
                            }));
                            if let Some(id) = second {
                                stack.push(TickFrame {
                                    chain: id,
                                    time: at,
                                    action: TickAction::ThenOpen,
                                });
                            }
                            return Ok(Some(TickFrame {
                                chain: id,
                                time: at,
                                action: TickAction::Open,
                            }));
                        }
                        runs[chain] = Some(finish(runs)?);
                        return Ok(Some(frame(TickAction::AfterOpen {
                            index: 0,
                            previous: None,
                        })));
                    }
                    TickAction::CheckOpen(first) => {
                        if opened.as_ref().expect("operand activation").is_err() {
                            ctx.close_order.release(runs, first, chain);
                        }
                        return Ok(None);
                    }
                    TickAction::ThenOpen => {
                        opened.take().expect("previous operand")?;
                        return Ok(Some(frame(TickAction::Open)));
                    }
                    TickAction::BindOpen { subquery } => {
                        if let Some(step) = subquery {
                            ctx.account.set_reads_unused(step.outer_unused);
                        }
                        let finish = bindings.pop().expect("pending operand binding");
                        opened.take().expect("opened operand")?;
                        runs[chain] = Some(bind(finish, runs)?);
                        return Ok(Some(frame(TickAction::AfterOpen {
                            index: 0,
                            previous: None,
                        })));
                    }
                    TickAction::AfterOpen { index, previous } => {
                        if let Some((slot, id)) = previous {
                            opened.take().expect("after-input operand")?;
                            debug_assert!(runs[id].is_some());
                            runs[chain]
                                .as_mut()
                                .unwrap()
                                .arguments
                                .as_mut()
                                .unwrap()
                                .reached(slot);
                        }
                        let owner = runs[chain].as_ref().expect("constructed operand");
                        if owner.run.plan.first > owner.run.plan.last
                            && let Some(args) = &owner.arguments
                            && let Some((slot, id)) = args.next_open(index, false)
                        {
                            stack.push(frame(TickAction::AfterOpen {
                                index: slot + 1,
                                previous: Some((slot, id)),
                            }));
                            return Ok(Some(TickFrame {
                                chain: id,
                                time: at,
                                action: TickAction::Open,
                            }));
                        }
                        opened = Some(Ok(()));
                        return Ok(None);
                    }
                    TickAction::Request => {
                        if chain != external_id && runs[chain].is_none() {
                            stack.push(frame(TickAction::Start));
                            return Ok(Some(frame(TickAction::Open)));
                        }
                        opened = Some(Ok(()));
                        return Ok(Some(frame(TickAction::Start)));
                    }
                    TickAction::Start => {
                        opened.take().expect("ready operand")?;
                        let node = if chain == external_id {
                            external.as_ref().unwrap().root
                        } else {
                            runs[chain].as_ref().unwrap().root
                        };
                        stack.push(frame(TickAction::Complete));
                        return Ok(Some(frame(TickAction::Visit(EvaluationFrame::new(
                            node, at,
                        )))));
                    }
                    _ => {}
                }
                let (owner, children) = if chain == external_id {
                    (external.as_deref_mut().expect("request root"), &mut *runs)
                } else {
                    child_run(runs, chain)
                };
                let row = rows.last_mut().unwrap_or(&mut *row);
                Self::tick_step(
                    owner,
                    children,
                    chain,
                    at,
                    action,
                    &mut stack,
                    &mut returned,
                    row,
                )
            })();
            match step {
                Ok(Some(frame)) => {
                    next = frame;
                    continue;
                }
                Ok(None) => {}
                Err(error) if opening => opened = Some(Err(error)),
                Err(error) => returned = Some(Err(error)),
            }
            let Some(frame) = stack.pop() else { break };
            next = frame;
        }
        if let Some(owner) = external {
            owner.evaluation_stack = stack;
        }
        if time.is_some() {
            returned.expect("completed tick").map(Some)
        } else {
            opened.expect("completed open").map(|()| None)
        }
    }

    fn tick_step(
        owner: &mut Self,
        children: &mut Runs<'r, 'q, Q>,
        chain: usize,
        at: i64,
        action: TickAction,
        stack: &mut AccountedVec<TickFrame>,
        returned: &mut Option<Result<Produced, ExecutionError>>,
        row: &mut Row,
    ) -> Result<Option<TickFrame>, ExecutionError> {
        let frame = |action| TickFrame {
            chain,
            time: at,
            action,
        };
        let visit_child =
            |stack: &mut AccountedVec<TickFrame>, child: usize, child_root: usize, at: i64| {
                stack.push(TickFrame {
                    chain: child,
                    time: at,
                    action: TickAction::Complete,
                });
                TickFrame {
                    chain: child,
                    time: at,
                    action: TickAction::Visit(EvaluationFrame::new(child_root, at)),
                }
            };
        match action {
            TickAction::BlockedArguments {
                mut index,
                previous,
            } => {
                let args = owner.arguments.as_mut().expect("blocked scalar input");
                if let Some((id, time)) = previous {
                    let result = returned.take().expect("completed scalar argument");
                    if let Err(error) = &result {
                        let (child, descendants) = child_run(children, id);
                        child.record_failure(descendants, time, error);
                        args.limit_failure(index - 1);
                    }
                    args.receive(index - 1, time, result, false, owner.run.account)?;
                }
                // The failed scalar prevents body activation. Earlier arguments
                // still advance on the request clock and can supply the first error.
                while args.next_active(&mut index, at).is_some() {
                    args.tick(index - 1);
                    // On one step the failed argument completed this tick when its owner opened.
                    if let arguments::ScalarRead::Child(id, time) = args.read(index - 1, at)
                        && children[id].as_ref().and_then(|child| child.complete) != Some(time)
                    {
                        stack.push(frame(TickAction::BlockedArguments {
                            index,
                            previous: Some((id, time)),
                        }));
                        return Ok(Some(visit_child(
                            stack,
                            id,
                            children[id].as_ref().expect("active argument").root,
                            time,
                        )));
                    }
                }
                *returned = Some(Ok(Produced::Blocked));
            }
            TickAction::Bind {
                local,
                mut position,
                previous,
            } => {
                let args = owner.arguments.as_mut().expect("sourced scalar");
                let defer = !matches!(owner.states[local.node], RuntimeState::Scalar(_))
                    && owner.run.plan.dynamic_smoothing();
                let mut resume = if let Some(source) = previous {
                    if children[source.child].is_some() {
                        args.reached(source.index);
                    }
                    let value = args.receive(
                        source.index,
                        source.time,
                        returned.take().expect("sourced scalar"),
                        defer,
                        owner.run.account,
                    )?;
                    Some((source.cursor, value))
                } else {
                    None
                };
                loop {
                    let operand = match &mut owner.states[local.node] {
                        RuntimeState::Scalar(operand) if position == 0 => Some(operand),
                        RuntimeState::Window(state) => {
                            state.operands.get_mut(position).map(|p| &mut p.1)
                        }
                        RuntimeState::Stored(state) => {
                            state.operands.get_mut(position).map(|p| &mut p.1)
                        }
                        RuntimeState::ComputedWindow(state) => {
                            state.operands.get_mut(position).map(|p| &mut p.1)
                        }
                        _ => None,
                    };
                    let Some(operand) = operand else { break };
                    let Some((ast, cursor)) = operand.advance_binding(
                        local.time,
                        resume.take(),
                        owner.run.control,
                        owner.run.account,
                    )?
                    else {
                        position += 1;
                        continue;
                    };
                    let index = args.index(ast)?;
                    args.tick(index);
                    match args.read(index, local.time) {
                        arguments::ScalarRead::Value(value) => resume = Some((cursor, value)),
                        arguments::ScalarRead::Child(child, time) => {
                            let source = ScalarSource {
                                index,
                                child,
                                time,
                                cursor,
                            };
                            stack.push(frame(TickAction::Bind {
                                local,
                                position,
                                previous: Some(source),
                            }));
                            return Ok(Some(TickFrame {
                                chain: child,
                                time,
                                action: TickAction::Request,
                            }));
                        }
                    }
                }
                *returned = Some(owner.reduce_node(children, local, row));
            }
            TickAction::Complete => {
                let value = returned.take().expect("completed operand")?;
                *returned = Some(owner.complete_tick(at, value));
            }
            TickAction::Input { mut parent, child } => {
                let produced = returned.take().expect("completed node")?;
                if matches!(produced, Produced::Blocked) {
                    *returned = Some(Ok(produced));
                    return Ok(None);
                }
                let ast = owner.nodes[child].ast;
                if owner.nodes[parent.node].children[0] == child {
                    Graph::order_matrix(
                        owner.nodes,
                        child,
                        produced,
                        &mut owner.states[..parent.node],
                        owner.run.control,
                        owner.run.account,
                    )?;
                    parent.input = Some(produced);
                } else {
                    let Produced::Scalar(value) = produced else {
                        unreachable!("scalar argument")
                    };
                    match &mut owner.states[parent.node] {
                        RuntimeState::Map(state) => state.scalar_values.push((ast, value)),
                        RuntimeState::Histogram(state) => state.set_scalar(ast, value),
                        RuntimeState::Rule(state) => {
                            state.set_parameter(value, owner.run.control, owner.run.account)
                        }
                        _ => unreachable!("operator with scalar arguments"),
                    }
                }
                return Ok(Some(frame(TickAction::Visit(parent))));
            }
            TickAction::Visit(mut local) => {
                if owner.blocked_before_input() {
                    return Ok(Some(frame(TickAction::BlockedArguments {
                        index: 0,
                        previous: None,
                    })));
                }
                let node = &owner.nodes[local.node];
                if local.next_child == 0
                    && let RuntimeState::Map(state) = &mut owner.states[local.node]
                {
                    state.scalar_values.clear();
                }
                if local.next_child < node.children.len() {
                    let position = if node.operation.parameters_first() {
                        (local.next_child + 1) % node.children.len()
                    } else {
                        local.next_child
                    };
                    let child = node.children[position];
                    let time = if position == 0 {
                        local.time
                    } else {
                        node.evaluation_time_ms.unwrap_or(local.time)
                    };
                    local.next_child += 1;
                    stack.push(frame(TickAction::Input {
                        parent: local,
                        child,
                    }));
                    return Ok(Some(frame(TickAction::Visit(EvaluationFrame::new(
                        child, time,
                    )))));
                }
                match &owner.states[local.node] {
                    RuntimeState::Binary(state) => {
                        stack.push(TickFrame {
                            chain,
                            time: local.time,
                            action: TickAction::Binary {
                                node: local.node,
                                left: None,
                                child: state.left,
                            },
                        });
                        return Ok(Some(visit_child(
                            stack,
                            state.left,
                            children[state.left].as_ref().unwrap().root,
                            local.time,
                        )));
                    }
                    RuntimeState::Subquery(_) => {
                        return Ok(Some(TickFrame {
                            chain,
                            time: local.time,
                            action: TickAction::Subquery {
                                node: local.node,
                                visited: None,
                            },
                        }));
                    }
                    RuntimeState::Scalar(_)
                        if owner
                            .arguments
                            .as_ref()
                            .is_some_and(|args| args.blocked(local.node)) =>
                    {
                        *returned = Some(Ok(Produced::Blocked))
                    }
                    RuntimeState::Scalar(_)
                    | RuntimeState::Window(_)
                    | RuntimeState::Stored(_)
                    | RuntimeState::ComputedWindow(_)
                        if owner.arguments.is_some() =>
                    {
                        return Ok(Some(frame(TickAction::Bind {
                            local,
                            position: 0,
                            previous: None,
                        })));
                    }
                    _ => *returned = Some(owner.reduce_node(children, local, row)),
                }
            }
            TickAction::Binary { node, left, child } => {
                let result = returned.take().expect("completed binary operand");
                if let Err(error) = &result {
                    let (operand, descendants) = child_run(children, child);
                    operand.record_failure(descendants, at, error);
                }
                let produced = result?;
                let Produced::Vector(value) = produced else {
                    if !matches!(produced, Produced::Blocked) {
                        return Err(ExecutionError::Internal);
                    }
                    *returned = Some(Ok(produced));
                    return Ok(None);
                };
                let RuntimeState::Binary(state) = &mut owner.states[node] else {
                    unreachable!("binary operand")
                };
                if let Some(left) = left {
                    let produced = state.evaluate(
                        children,
                        owner.nodes[node].ast,
                        at,
                        &mut owner.run,
                        left,
                        value,
                    )?;
                    *returned = Some(Ok(owner.settle(node, produced)));
                } else {
                    let child = state.right;
                    stack.push(frame(TickAction::Binary {
                        node,
                        left: Some(value),
                        child,
                    }));
                    return Ok(Some(visit_child(
                        stack,
                        child,
                        children[child].as_ref().unwrap().root,
                        at,
                    )));
                }
            }
            TickAction::Subquery { node, visited } => {
                let RuntimeState::Subquery(state) = &mut owner.states[node] else {
                    unreachable!("subquery operand")
                };
                let id = state.child;
                let child = children[id].as_mut().expect("subquery producer");
                if let Some(step) = visited {
                    row.set_reads_unused(step.outer_unused);
                    let result = returned.take().expect("completed subquery operand");
                    if let Err(error) = result
                        .and_then(|value| state.receive(child, value, at, &mut owner.run, row))
                    {
                        state.blocked = true;
                        owner.run.progress.fail(0);
                        return Err(error);
                    }
                }
                if let Some(inner) = state.next_time(at) {
                    let step = InnerStep::new(state.windows, at, owner.run.account);
                    row.set_reads_unused(step.unused(inner, stack));
                    stack.push(frame(TickAction::Subquery {
                        node,
                        visited: Some(step),
                    }));
                    return Ok(Some(visit_child(stack, id, child.root, inner)));
                }
                if !state.blocked && state.finish_discard() {
                    let (child, operands) = child_run(children, id);
                    child.finish_operators(operands)?;
                    child.finish_work(operands, false)?;
                    owner
                        .run
                        .progress
                        .add(child.logical_units(operands, child.run.plan.last));
                }
                // The function above a subquery runs after every step of it.
                let failed = owner.single_step && children[..=id].iter().flatten().any(Self::fails);
                *returned = Some(Ok(if state.blocked || failed {
                    Produced::Blocked
                } else {
                    Produced::Vector(node)
                }));
            }
            _ => unreachable!("setup action already handled"),
        }
        Ok(None)
    }
}
