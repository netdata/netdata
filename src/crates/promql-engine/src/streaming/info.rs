// SPDX-License-Identifier: GPL-3.0-or-later
//! Enrich the productive base vector at an instant using the info metrics' source timestamps.
use super::*;

pub(super) fn enrich<Q: QueryProvider>(
    node: NodeId,
    base: &mut TickVector,
    labels: &mut AccountedVec<OwnedLabels>,
    catalog: &Catalog<'_, Q>,
    time: i64,
    run: &mut FoldRun<'_>,
    row: &mut Row<'_>,
    mut base_labels: impl FnMut(
        usize,
        &Control,
        &QueryAccounting,
    ) -> Result<OwnedLabels, ExecutionError>,
) -> Result<(), ExecutionError> {
    let (control, account) = (run.control, run.account);
    let mut descriptors = AccountedVec::new(account, MemoryKind::Workspace);
    for sample in &base.samples {
        let labels = base_labels(sample.ordinal, control, account)?;
        descriptors.push(crate::evaluator_roster::Descriptor {
            hash: crate::label_hash::full(&labels, control, account)?,
            labels,
            ordinal: sample.ordinal,
            drop_name: sample.drop_name,
            first_order: descriptors.len(),
            sources: 0..0,
            kinds: sample.value.as_ref().kind_bit(),
            heads: Default::default(),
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
    let (plan, notes) = crate::info::Plan::prepare_with(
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
                crate::streaming::open_cursor(series, window.data_bounds, control, account)?;
            let mut kind = crate::instant_select::Plain(|value: SampleValueRef<'_>| {
                Ok(!matches!(value, SampleValueRef::Float(_)))
            });
            let point = crate::streaming::visit_selected_row(&mut reader, window, row, &mut kind)?;
            reader.close(row)?;
            if let Some((timestamp, _, false)) = point {
                timestamps.push(timestamp);
            }
            Ok(point.map(|(timestamp, _, histogram)| (timestamp, histogram)))
        },
    )?;
    run.notes.merge(
        notes,
        &run.compiled.expression.source,
        Some(control),
        account,
    )?;
    let enriched = plan.instant_labels(&timestamps, control, account)?;
    let mut retained = 0;
    for (index, output) in enriched.into_iter().enumerate() {
        control.check()?;
        let Some(output) = output else { continue };
        let sample = &mut base.samples[index];
        // The child's only lookup is complete. Move its value out of the cursor resume token.
        if let TickValue::Selected(point) = &mut sample.value {
            sample.value =
                TickValue::Computed(point.take().ok_or(ExecutionError::Internal)?.into_value());
        }
        sample.ordinal = labels.len();
        sample.source_start_time_ms = 0;
        labels.push(output);
        if index != retained {
            base.samples.swap(retained, index);
        }
        retained += 1;
    }
    base.samples.truncate(retained);
    base.set_computed_time(time);
    Ok(())
}
