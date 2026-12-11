// SPDX-License-Identifier: GPL-3.0-or-later
//! Scalar-valued graph children. Each source shares the parent tick and owns its cursor.
use super::*;

struct Pending<'r, 'q> {
    graph: &'r mut Graph<'q>,
    resources: &'r mut [ChainResources],
    tables: &'r mut [ChainTables<'r>],
}

struct Argument<'r, 'q, Q: QueryProvider + 'q>
where
    'q: 'r,
{
    owner: usize,
    node: NodeId,
    before_input: bool,
    evaluation_time: Option<i64>,
    pending: Option<Pending<'r, 'q>>,
    active: Option<AccountedBox<GraphRun<'r, 'q, Q>>>,
    current: Option<(i64, f64)>,
}

pub(in super::super) struct Arguments<'r, 'q, Q: QueryProvider + 'q>
where
    'q: 'r,
{
    slots: AccountedVec<Argument<'r, 'q, Q>>,
    failure: Option<AccountedBox<ArgumentFailure>>,
    compiled: &'q CompiledQuery,
    catalog: &'r Catalog<'q, Q>,
    scope: EvaluationScope<'r>,
    control: &'r Control,
    account: &'r QueryAccounting,
}

struct ArgumentFailure {
    index: usize,
    // A blocked child owns its terminal error until its remaining inputs complete.
    error: Option<ExecutionError>,
}

fn take_slots<'a, T>(slots: &mut std::slice::IterMut<'a, T>, count: usize) -> &'a mut [T] {
    let (head, tail) = std::mem::take(slots).into_slice().split_at_mut(count);
    *slots = tail.iter_mut();
    head
}

impl<'r, 'q, Q: QueryProvider + 'q> Arguments<'r, 'q, Q>
where
    'q: 'r,
{
    pub(super) fn new(
        specs: &'r mut [ArgumentGraph<'q>],
        compiled: &'q CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &mut std::slice::IterMut<'r, ChainResources>,
        tables: &mut std::slice::IterMut<'r, ChainTables<'r>>,
    ) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut slots = AccountedVec::with_capacity_in(specs.len(), Some(&workspace));
        for spec in specs {
            slots.push(Argument {
                owner: spec.owner,
                node: spec.node,
                before_input: spec.before_input,
                evaluation_time: spec.evaluation_time,
                current: None,
                pending: Some(Pending {
                    graph: &mut spec.graph,
                    resources: take_slots(resources, spec.resources),
                    tables: take_slots(tables, spec.resources),
                }),
                active: None,
            });
        }
        Self {
            slots,
            failure: None,
            compiled,
            catalog,
            scope,
            control,
            account,
        }
    }

    fn open(&mut self, index: usize) -> Result<(), ExecutionError> {
        let slot = &mut self.slots[index];
        if let Some(pending) = slot.pending.take() {
            let graph = GraphRun::new(
                pending.graph,
                self.compiled,
                self.catalog,
                self.scope,
                self.control,
                self.account,
                &mut pending.resources.iter_mut(),
                &mut pending.tables.iter_mut(),
                true,
            )?;
            slot.active = Some(AccountedBox::new(
                graph,
                &AllocationContext::new(self.account, MemoryKind::Workspace),
            ));
        }
        Ok(())
    }

    fn evaluate(
        &mut self,
        index: usize,
        time: i64,
        row: &mut Row,
        defer: bool,
    ) -> Result<f64, ExecutionError> {
        if self
            .failure
            .as_ref()
            .is_some_and(|fail| index > fail.index || index == fail.index && fail.error.is_some())
        {
            return Ok(f64::NAN);
        }
        let result = self.evaluate_value(index, time, row);
        let error = match result {
            Ok(Some(value)) => return Ok(value),
            Ok(None) => None,
            Err(error) if defer && numeric::deferrable(&error) => Some(error),
            Err(error) => return Err(error),
        };
        self.failure = Some(AccountedBox::new(
            ArgumentFailure { index, error },
            &AllocationContext::new(self.account, MemoryKind::Workspace),
        ));
        // Binding requires a scalar. The owner checks blocked() before consuming it.
        Ok(f64::NAN)
    }

    pub(super) fn failed(&self) -> bool {
        self.failure.is_some()
    }

    pub(in super::super) fn blocked(&self, owner: usize) -> bool {
        self.failure
            .as_ref()
            .is_some_and(|fail| self.slots[fail.index].owner == owner)
    }

    fn evaluate_value(
        &mut self,
        index: usize,
        time: i64,
        row: &mut Row,
    ) -> Result<Option<f64>, ExecutionError> {
        let time = self.slots[index].evaluation_time.unwrap_or(time);
        if let Some((at, value)) = self.slots[index].current
            && at == time
        {
            return Ok(Some(value));
        }
        self.open(index)?;
        let slot = &mut self.slots[index];
        let graph = slot.active.as_mut().expect("reached scalar argument");
        let produced = graph.evaluate_tick(time, row)?;
        if matches!(produced, Produced::Blocked) {
            return Ok(None);
        }
        let Produced::Scalar(value) = produced else {
            unreachable!("scalar argument compiled as a scalar graph");
        };
        slot.current = Some((time, value));
        Ok(Some(value))
    }

    pub(super) fn open_empty(&mut self, before_input: bool) -> Result<(), ExecutionError> {
        for index in 0..self.slots.len() {
            if self.slots[index].before_input == before_input {
                self.open(index)?;
            }
        }
        Ok(())
    }

    pub(super) fn before_open(
        &mut self,
        time: Option<i64>,
        defer: bool,
    ) -> Result<(), ExecutionError> {
        let Some(time) = time else {
            return self.open_empty(true);
        };
        if self.slots.iter().any(|slot| slot.before_input) {
            let mut row = Row::new(self.control, self.account);
            row.begin()?;
            let result: Result<(), ExecutionError> = (|| {
                for index in 0..self.slots.len() {
                    if self.slots[index].before_input {
                        self.evaluate(index, time, &mut row, defer)?;
                    }
                }
                Ok(())
            })();
            row.end();
            result?;
        }
        Ok(())
    }

    pub(in super::super) fn value(
        &mut self,
        node: NodeId,
        time: i64,
        row: &mut Row,
        defer: bool,
    ) -> Result<f64, ExecutionError> {
        let index = self
            .slots
            .iter()
            .position(|slot| slot.node == node)
            .ok_or(ExecutionError::Internal)?;
        self.evaluate(index, time, row, defer)
    }

    pub(super) fn units(&self, time: i64, failure: bool) -> u64 {
        let mut total = 0;
        let end = self
            .failure
            .as_ref()
            .map_or(self.slots.len(), |fail| fail.index + 1);
        for slot in &self.slots[..end] {
            if let Some(child) = &slot.active {
                let at = slot.evaluation_time.unwrap_or(time);
                let failed = failure.then(|| child.failure_units(at)).flatten();
                crate::statistics::add_units(
                    &mut total,
                    failed.unwrap_or_else(|| child.logical_units(at)),
                    self.account,
                );
            }
        }
        total
    }

    pub(super) fn sync_resources(&mut self) {
        for slot in &mut self.slots {
            if let Some(child) = &mut slot.active {
                child.sync_resources();
            }
        }
    }

    pub(super) fn finish_at(
        &mut self,
        owner: usize,
        parent: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let mut input = self
            .slots
            .iter()
            .any(|slot| slot.owner == owner && slot.before_input && slot.active.is_some())
            .then(|| std::mem::replace(parent.notes, AnnotationBuilder::new(parent.account)));
        for (index, slot) in self
            .slots
            .iter_mut()
            .enumerate()
            .filter(|(_, slot)| slot.owner == owner)
        {
            if let Some(failure) = &mut self.failure
                && failure.index == index
                && let Some(error) = failure.error.take()
            {
                return Err(error);
            }
            if !slot.before_input
                && let Some(input) = input.take()
            {
                parent.notes.merge(
                    input,
                    &parent.compiled.expression.source,
                    Some(parent.control),
                    parent.account,
                )?;
            }
            if let Some(child) = &mut slot.active {
                let result = child.finish_evaluation(false);
                child.merge_notes(parent)?;
                result?;
            }
        }
        if let Some(input) = input {
            parent.notes.merge(
                input,
                &parent.compiled.expression.source,
                Some(parent.control),
                parent.account,
            )?;
        }
        Ok(())
    }
}
