// SPDX-License-Identifier: GPL-3.0-or-later
//! Bind each productive base to the info series elected by its original source timestamp.
use super::*;

use crate::{
    base::accounting::AllocationContext,
    functions::info::{Cache, range::Range},
    storage::VectorCursor,
};

pub(super) struct State<C: VectorCursor> {
    pub(super) labels: Cache,
    range: Option<AccountedBox<Range<C>>>,
    pub(super) output: Option<TickVector>,
    pub(super) fixed_done: bool,
    instant_notes: Option<AccountedBox<AnnotationBuilder>>,
    pub(super) units: u64,
}

impl<C: VectorCursor> State<C> {
    pub(super) fn new(account: &QueryAccounting) -> Self {
        Self {
            labels: Cache::new(account),
            range: None,
            output: None,
            fixed_done: false,
            instant_notes: None,
            units: 0,
        }
    }

    pub(super) fn sync_resources(&mut self) {
        if let Some(range) = &mut self.range {
            range.sync_resources();
        }
    }

    pub(super) fn keeps_failure(&self) -> bool {
        self.range.as_ref().is_some_and(|range| range.join_failed())
    }

    pub(super) fn finish(&mut self, run: &mut FoldRun<'_>) -> Result<(), ExecutionError> {
        if let Some(mut range) = self.range.take() {
            let row = Row::new(run.control, run.account);
            let result = range.finish(&mut self.units, &row)?;
            if result {
                let notes =
                    std::mem::replace(&mut range.notes, AnnotationBuilder::new(run.account));
                run.notes.merge(
                    notes,
                    &run.compiled.expression.source,
                    Some(run.control),
                    run.account,
                )?;
            }
        }
        if let Some(notes) = self.instant_notes.take() {
            run.notes.merge(
                notes.into_inner(),
                &run.compiled.expression.source,
                Some(run.control),
                run.account,
            )?;
        }
        Ok(())
    }
}

pub(super) fn bindings<'r, 'q: 'r, Q: QueryProvider + 'q>(
    node: NodeId,
    base: &TickVector,
    state: &mut State<<crate::plan::catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>,
    catalog: &'r Catalog<'q, Q>,
    time: i64,
    run: &mut FoldRun<'r>,
    row: &mut Row<'_>,
    mut base_labels: impl FnMut(
        usize,
        &Control,
        &QueryAccounting,
    ) -> Result<OwnedLabels, ExecutionError>,
) -> Result<AccountedVec<Option<usize>>, ExecutionError> {
    let (control, account) = (run.control, run.account);
    let prepared = run.scope.prepared;
    let header = prepared.scope_header(node, prepared.evaluator_header());
    let mut ids = AccountedVec::new(account, MemoryKind::Workspace);
    let mut samples = base.samples.iter();
    let mut emit = |key: Option<(OwnedLabels, u64)>| -> Result<(), ExecutionError> {
        let sample = samples.next().expect("one info decision per active base");
        ids.push(
            key.map(|(labels, hash)| {
                state.labels.intern(
                    labels,
                    hash,
                    sample.ordinal,
                    sample.drop_name,
                    control,
                    account,
                )
            })
            .transpose()?,
        );
        Ok(())
    };
    if prepared.header.step_ms == 0 && Grid::from(header).steps() == Ok(1) {
        let (keys, notes) = instant(node, base, catalog, time, run, row, base_labels)?;
        for key in keys {
            emit(key)?;
        }
        if !notes.is_empty() {
            state.instant_notes = Some(AccountedBox::new(
                notes,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ));
        }
    } else {
        if state.range.is_none() {
            let scope = run.compiled.evaluation_options(header, time, prepared);
            let range = crate::functions::info::range::open(
                (node, &run.compiled.expression, prepared),
                catalog,
                scope,
                run.scope.data_bounds,
                control,
                account,
            )?;
            state.range = Some(AccountedBox::new(
                range,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ));
        }
        let range = state.range.as_mut().expect("initialized range info");
        for sample in &base.samples {
            range.observe_base(
                sample.ordinal,
                || base_labels(sample.ordinal, control, account),
                control,
                account,
            )?;
        }
        range.advance(time, row)?;
        range.join(
            time,
            base.samples.iter().map(|sample| sample.ordinal),
            control,
            account,
            &mut emit,
        )?;
        if range.join_failed() {
            // The query ends with that error. Until then no consumer may see two rows with equal labels.
            ids.fill(None);
        }
    }
    Ok(ids)
}

fn instant<Q: QueryProvider>(
    node: NodeId,
    base: &TickVector,
    catalog: &Catalog<'_, Q>,
    time: i64,
    run: &mut FoldRun<'_>,
    row: &mut Row<'_>,
    mut base_labels: impl FnMut(
        usize,
        &Control,
        &QueryAccounting,
    ) -> Result<OwnedLabels, ExecutionError>,
) -> Result<(AccountedVec<Option<(OwnedLabels, u64)>>, AnnotationBuilder), ExecutionError> {
    let (control, account) = (run.control, run.account);
    let mut descriptors = AccountedVec::new(account, MemoryKind::Workspace);
    for sample in &base.samples {
        let labels = base_labels(sample.ordinal, control, account)?;
        descriptors.push(crate::plan::descriptors::Descriptor {
            hash: crate::model::label_hash::full(&labels, control, account)?,
            labels,
            ordinal: sample.ordinal,
            kinds: sample.value.as_ref().kind_bit(),
        });
    }
    let prepared = run.scope.prepared;
    let header = prepared.scope_header(node, prepared.evaluator_header());
    let options = run.compiled.evaluation_options(
        OutputHeader {
            start_ms: time,
            end_ms: time,
            ..header
        },
        time,
        prepared,
    );
    let mut timestamps = AccountedVec::new(account, MemoryKind::Workspace);
    let (plan, notes) = crate::functions::info::Plan::prepare_with(
        descriptors,
        (node, &run.compiled.expression, prepared),
        catalog,
        (options, run.scope.data_bounds, run.progress),
        control,
        account,
        |series, window| -> Result<_, ExecutionError> {
            if window.data_bounds.start_ms > window.data_bounds.end_ms {
                return Ok(None);
            }
            let mut reader =
                crate::eval::series::open_cursor(series, window.data_bounds, control, account)?;
            let mut kind = crate::eval::instant_select::Plain(|value: SampleValueRef<'_>| {
                Ok(!matches!(value, SampleValueRef::Float(_)))
            });
            let point =
                crate::eval::series::visit_selected_row(&mut reader, window, row, &mut kind)?;
            reader.close(row)?;
            if let Some((timestamp, _, false)) = point {
                row.samples_read(1);
                timestamps.push(timestamp);
            }
            Ok(point.map(|(timestamp, _, histogram)| (timestamp, histogram)))
        },
    )?;
    Ok((plan.instant_labels(&timestamps, control, account)?, notes))
}

pub(super) fn apply(
    base: &mut TickVector,
    ids: AccountedVec<Option<usize>>,
    labels: &Cache,
    time: i64,
    control: &Control,
    mut resume: impl FnMut(usize, ResumePoint<ValueParts>) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    let mut retained = 0;
    for (index, id) in ids.into_iter().enumerate() {
        control.check()?;
        let sample = &mut base.samples[index];
        let Some(id) = id else {
            if let Some((source, point)) = sample.value.take_resume() {
                resume(source, point)?;
            }
            continue;
        };
        sample.ordinal = id;
        sample.drop_name = labels.source(id).1;
        sample.value.set_start(0);
        if index != retained {
            base.samples.swap(retained, index);
        }
        retained += 1;
    }
    base.samples.truncate(retained);
    base.set_computed_time(time);
    Ok(())
}
