// SPDX-License-Identifier: GPL-3.0-or-later
//! Scalar-valued graph children. Each source shares the parent tick and owns its cursor.
use super::*;

struct Argument {
    owner: usize,
    node: NodeId,
    child: usize,
    before_input: bool,
    // Set for an owner that evaluates once and repeats its answer at every tick.
    evaluation_time: Option<i64>,
    reads: u32,
    reached: bool,
    current: Option<(i64, f64)>,
}

pub(in super::super) struct Arguments {
    slots: AccountedVec<Argument>,
    failure: Option<AccountedBox<ArgumentFailure>>,
}

struct ArgumentFailure {
    index: usize,
    // A blocked child owns its terminal error until its remaining inputs complete.
    error: Option<ExecutionError>,
}

pub(super) enum ScalarRead {
    Value(f64),
    Child(usize, i64),
}

impl Arguments {
    pub(super) fn new(specs: &[ArgumentGraph], account: &QueryAccounting) -> Self {
        let mut slots = AccountedVec::with_capacity_in(
            specs.len(),
            Some(&AllocationContext::new(account, MemoryKind::Workspace)),
        );
        for spec in specs {
            slots.push(Argument {
                owner: spec.owner,
                node: spec.node,
                child: spec.graph,
                before_input: spec.before_input,
                evaluation_time: spec.evaluation_time,
                reads: 0,
                reached: false,
                current: None,
            });
        }
        Self {
            slots,
            failure: None,
        }
    }

    pub(super) fn index(&self, ast: NodeId) -> Result<usize, ExecutionError> {
        self.slots
            .iter()
            .position(|s| s.node == ast)
            .ok_or(ExecutionError::Internal)
    }

    pub(super) fn next_open(&self, first: usize, before: bool) -> Option<(usize, usize)> {
        self.slots
            .iter()
            .enumerate()
            .skip(first)
            .find(|(_, s)| s.before_input == before)
            .map(|(i, s)| (i, s.child))
    }

    pub(super) fn reached(&mut self, index: usize) {
        self.slots[index].reached = true;
    }

    /// Records that the owner uses the slot's value at one more tick.
    pub(super) fn tick(&mut self, index: usize) {
        let slot = &mut self.slots[index];
        if slot.evaluation_time.is_some() {
            slot.reads = slot.reads.saturating_add(1);
        }
    }

    /// How many times the slot's sample statistics count. Go evaluates a step-invariant expression
    /// once and counts its samples at every step of the enclosing evaluation (engine.go, eval of
    /// StepInvariantExpr), the samples of its scalar parameters included.
    pub(super) fn sample_copies(&self, index: usize) -> i64 {
        let slot = &self.slots[index];
        if slot.evaluation_time.is_some() {
            i64::from(slot.reads.max(1))
        } else {
            1
        }
    }

    pub(super) fn read(&self, index: usize, time: i64) -> ScalarRead {
        if self
            .failure
            .as_ref()
            .is_some_and(|fail| index > fail.index || index == fail.index && fail.error.is_some())
        {
            return ScalarRead::Value(f64::NAN);
        }
        let slot = &self.slots[index];
        let time = slot.evaluation_time.unwrap_or(time);
        if let Some((at, value)) = slot.current
            && at == time
        {
            ScalarRead::Value(value)
        } else {
            ScalarRead::Child(slot.child, time)
        }
    }

    pub(super) fn receive(
        &mut self,
        index: usize,
        time: i64,
        result: Result<Produced, ExecutionError>,
        defer: bool,
        account: &QueryAccounting,
    ) -> Result<f64, ExecutionError> {
        let error = match result {
            Ok(Produced::Scalar(value)) => {
                self.slots[index].current = Some((time, value));
                return Ok(value);
            }
            Ok(Produced::Blocked) => None,
            Ok(Produced::Vector(_)) => unreachable!("scalar argument"),
            Err(error) if defer && numeric::deferrable(&error) => Some(error),
            Err(error) => return Err(error),
        };
        self.failure = Some(AccountedBox::new(
            ArgumentFailure { index, error },
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
        Ok(f64::NAN)
    }

    pub(super) fn failed(&self) -> bool {
        self.failure.is_some()
    }

    pub(super) fn blocked_before_input(&self) -> bool {
        self.failure.as_ref().is_some_and(|failure| {
            failure.error.is_none() && self.slots[failure.index].before_input
        })
    }

    pub(super) fn limit_failure(&mut self, index: usize) {
        self.failure.as_mut().expect("blocked arguments").index = index;
    }

    pub(in super::super) fn blocked(&self, owner: usize) -> bool {
        self.failure
            .as_ref()
            .is_some_and(|fail| self.slots[fail.index].owner == owner)
    }

    pub(super) fn next_active(&self, index: &mut usize, time: i64) -> Option<(usize, i64)> {
        let end = self
            .failure
            .as_ref()
            .map_or(self.slots.len(), |fail| fail.index + 1);
        while *index < end {
            let slot = &self.slots[*index];
            *index += 1;
            if slot.reached {
                return Some((slot.child, slot.evaluation_time.unwrap_or(time)));
            }
        }
        None
    }

    pub(super) fn before_finish(
        &self,
        owner: usize,
        parent: &mut FoldRun<'_>,
    ) -> Option<AnnotationBuilder> {
        self.slots
            .iter()
            .any(|slot| slot.owner == owner && slot.before_input && slot.reached)
            .then(|| std::mem::replace(parent.notes, AnnotationBuilder::new(parent.account)))
    }

    pub(super) fn next_finish(
        &mut self,
        owner: usize,
        next: &mut usize,
        input: &mut Option<AnnotationBuilder>,
        parent: &mut FoldRun<'_>,
    ) -> Result<Option<usize>, ExecutionError> {
        while let Some(slot) = self.slots.get(*next) {
            let index = *next;
            *next += 1;
            if slot.owner != owner {
                continue;
            }
            if let Some(failure) = &mut self.failure
                && failure.index == index
                && let Some(error) = failure.error.take()
            {
                return Err(error);
            }
            if !slot.before_input
                && let Some(notes) = input.take()
            {
                parent.notes.merge(
                    notes,
                    &parent.compiled.expression.source,
                    Some(parent.control),
                    parent.account,
                )?;
            }
            if slot.reached {
                return Ok(Some(slot.child));
            }
        }
        if let Some(notes) = input.take() {
            parent.notes.merge(
                notes,
                &parent.compiled.expression.source,
                Some(parent.control),
                parent.account,
            )?;
        }
        Ok(None)
    }
}
