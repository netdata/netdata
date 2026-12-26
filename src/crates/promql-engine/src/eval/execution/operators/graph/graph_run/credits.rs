// SPDX-License-Identifier: GPL-3.0-or-later
//! Resolve logical credits in operand order, including partial results on failure.
use super::*;

#[derive(Clone, Copy)]
pub(super) enum Credit {
    Total,
    Failure,
    Progress,
    Binary(bool),
    Arguments(bool),
}

impl<'r, 'q, Q> GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn own_units(&self, time: i64) -> u64 {
        let copies = self.run.plan.fixed.map_or(0, |fixed| {
            let elapsed = time.saturating_sub(self.run.plan.first);
            if elapsed < 0 {
                return 0;
            }
            let step = self.run.plan.schedule.step_ms;
            let prior = if step > 0 { elapsed / step } else { 0 };
            prior
                .saturating_add(i64::from(self.complete == Some(time)))
                .min(fixed.copies)
        });
        self.units_for_copies(copies)
    }

    pub(super) fn units_for_copies(&self, copies: i64) -> u64 {
        let own = if self.fixed {
            crate::base::statistics::repeated_units(
                self.run.progress.units(),
                copies,
                self.run.account,
            )
        } else {
            self.run.progress.units()
        };
        let mut total = own;
        if self.has_info {
            for state in &self.states {
                let RuntimeState::Info(info) = state else {
                    continue;
                };
                let units = if self.fixed && info.fixed_done {
                    crate::base::statistics::repeated_units(info.units, copies, self.run.account)
                } else {
                    info.units
                };
                crate::base::statistics::add_units(&mut total, units, self.run.account);
            }
        }
        total
    }

    pub(super) fn invariant_unwrap_failed(&self) -> bool {
        self.states.iter().any(|state| {
            matches!(state, RuntimeState::Map(state) if state.invariant_error(MatrixConsumer::Invariant))
        })
    }

    pub(super) fn logical_units(&self, runs: &Runs<'r, 'q, Q>, time: i64) -> u64 {
        self.count_units(runs, time, Credit::Total)
            .expect("total is defined")
    }

    pub(super) fn failure_units(&self, runs: &Runs<'r, 'q, Q>, time: i64) -> Option<u64> {
        self.count_units(runs, time, Credit::Failure)
    }

    pub(super) fn record_failure(&self, runs: &Runs<'r, 'q, Q>, time: i64, error: &ExecutionError) {
        // An interrupted operand has no count of its own, so each operation above it would walk all
        // operands again. An interrupted query reports what it has counted so far.
        if error.is_interruption() {
            return;
        }
        if let Some(units) = self.failure_units(runs, time) {
            self.run.progress.publish_total(units);
        } else if matches!(
            error,
            ExecutionError::Evaluation(
                EvaluationError::Invalid(_)
                    | EvaluationError::Runtime(_)
                    | EvaluationError::WrappedRuntime(_)
            )
        ) {
            // Fixed input is private until it has successfully produced a value for replication.
            self.run.progress.fail(if self.fixed {
                0
            } else {
                self.logical_units(runs, time)
            });
        }
    }

    pub(super) fn count_units(
        &self,
        runs: &Runs<'r, 'q, Q>,
        time: i64,
        credit: Credit,
    ) -> Option<u64> {
        #[derive(Clone, Copy)]
        struct Request {
            id: usize,
            time: i64,
            credit: Credit,
        }

        enum Visit {
            Read(Request),
            Add(Request),
            Sum(u64),
            Fallback(Request),
            RightFailure {
                left: Request,
                right: Request,
            },
            AddIfFailed(Request),
            Arguments {
                owner: Request,
                index: usize,
                sum: u64,
            },
        }

        let root = runs.len();
        let account = self.run.account;
        let mut stack = Vec::new();
        let mut result = None;
        let mut next = Visit::Read(Request {
            id: root,
            time,
            credit,
        });
        loop {
            match next {
                Visit::Read(req) => {
                    let owner = if req.id == root {
                        self
                    } else {
                        runs[req.id].as_ref().expect("active operand")
                    };
                    let at = |credit| Request { credit, ..req };
                    match req.credit {
                        Credit::Total => {
                            result = Some(owner.own_units(req.time));
                            if owner.has_binary {
                                stack.push(Visit::Add(at(Credit::Binary(false))));
                            }
                            if owner.arguments.is_some() {
                                stack.push(Visit::Add(at(Credit::Arguments(false))));
                            }
                        }
                        Credit::Failure => {
                            if owner.run.plan.dynamic_smoothing()
                                && matches!(owner.states.first(), Some(RuntimeState::Subquery(s)) if s.blocked)
                            {
                                result = Some(0);
                            } else if owner.run.plan.dynamic_smoothing()
                                && owner.arguments.as_ref().is_some_and(|a| a.failed())
                            {
                                next = Visit::Read(at(Credit::Arguments(true)));
                                continue;
                            } else {
                                result = owner.run.progress.failure();
                                if result.is_none() && owner.invariant_unwrap_failed() {
                                    next = Visit::Read(at(Credit::Total));
                                    continue;
                                }
                                if owner.arguments.is_some() {
                                    stack.push(Visit::Add(at(Credit::Arguments(true))));
                                    stack.push(Visit::Fallback(at(if owner.has_binary {
                                        Credit::Binary(false)
                                    } else {
                                        Credit::Progress
                                    })));
                                }
                                if result.is_none() && owner.has_binary {
                                    next = Visit::Read(at(Credit::Binary(true)));
                                    continue;
                                }
                            }
                        }
                        Credit::Progress => result = Some(owner.run.progress.units()),
                        Credit::Binary(failed) => {
                            let RuntimeState::Binary(state) = &owner.states[0] else {
                                unreachable!("binary owner")
                            };
                            let left = Request {
                                id: state.left,
                                credit: Credit::Total,
                                ..req
                            };
                            let right = Request {
                                id: state.right,
                                ..left
                            };
                            if failed {
                                stack.push(Visit::RightFailure {
                                    left,
                                    right: Request {
                                        credit: Credit::Failure,
                                        ..right
                                    },
                                });
                                next = Visit::Read(Request {
                                    credit: Credit::Failure,
                                    ..left
                                });
                            } else {
                                // A blocked left operand can leave the right unexpanded.
                                if runs[state.right].is_some() {
                                    stack.push(Visit::Add(right));
                                }
                                next = Visit::Read(left);
                            }
                            continue;
                        }
                        Credit::Arguments(_) => {
                            result = Some(0);
                            next = Visit::Arguments {
                                owner: req,
                                index: 0,
                                sum: 0,
                            };
                            continue;
                        }
                    }
                }
                Visit::Arguments {
                    owner,
                    mut index,
                    mut sum,
                } => {
                    let chain = if owner.id == root {
                        self
                    } else {
                        runs[owner.id].as_ref().unwrap()
                    };
                    let args = chain.arguments.as_ref().expect("argument graph");
                    // The subtotal belongs to the slot before `index`; the first visit adds none.
                    let copies = index
                        .checked_sub(1)
                        .map_or(1, |slot| args.sample_copies(slot));
                    crate::base::statistics::add_units(
                        &mut sum,
                        crate::base::statistics::repeated_units(
                            result.expect("argument subtotal"),
                            copies,
                            account,
                        ),
                        account,
                    );
                    if let Some((id, time)) = args.next_active(&mut index, owner.time) {
                        let child = Request {
                            id,
                            time,
                            credit: Credit::Total,
                        };
                        stack.push(Visit::Arguments { owner, index, sum });
                        next = if matches!(owner.credit, Credit::Arguments(true)) {
                            stack.push(Visit::Fallback(child));
                            Visit::Read(Request {
                                credit: Credit::Failure,
                                ..child
                            })
                        } else {
                            Visit::Read(child)
                        };
                        continue;
                    }
                    result = Some(sum);
                }
                Visit::Fallback(req) if result.is_none() => {
                    next = Visit::Read(req);
                    continue;
                }
                Visit::RightFailure { left, right } if result.is_none() => {
                    stack.push(Visit::AddIfFailed(left));
                    next = Visit::Read(right);
                    continue;
                }
                Visit::AddIfFailed(req) if result.is_some() => {
                    next = Visit::Add(req);
                    continue;
                }
                Visit::Add(req) => {
                    stack.push(Visit::Sum(result.expect("first operand credit")));
                    next = Visit::Read(req);
                    continue;
                }
                Visit::Sum(mut total) => {
                    crate::base::statistics::add_units(
                        &mut total,
                        result.expect("second operand credit"),
                        account,
                    );
                    result = Some(total);
                }
                Visit::Fallback(_) | Visit::RightFailure { .. } | Visit::AddIfFailed(_) => {}
            }
            let Some(frame) = stack.pop() else {
                return result;
            };
            next = frame;
        }
    }
}
