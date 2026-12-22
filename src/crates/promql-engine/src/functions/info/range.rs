// SPDX-License-Identifier: GPL-3.0-or-later
//! One forward lookup per candidate. Final base membership determines the narrow selection.
use super::*;
use crate::{
    base::accounting::AccountedBox,
    eval::execution::ExecutionError,
    eval::instant_select::{Plain, ProjectedSeed},
    eval::series::{CursorSource, Row, SeriesReader, open_cursor, visit_once_row},
    plan::catalog::SelectedSeries,
    storage::VectorCursor,
};

#[derive(Clone, Copy)]
struct Tie {
    tick: i64,
    existing: usize,
    timestamp: i64,
}

enum Failure {
    Histogram,
    Source(AccountedBox<ExecutionError>),
}

struct Candidate<C: VectorCursor> {
    reader: Option<SeriesReader<CursorSource<C>>>,
    seed: Option<ProjectedSeed<bool>>,
    presence: u8,
    eligible: bool,
    alias: bool,
    units: u64,
    /// How many of `units` come from steps whose reads no outer window holds. Fits in the padding.
    unused: u32,
    failure: Option<Failure>,
    tie: Option<AccountedBox<Tie>>,
}

impl<C: VectorCursor> Candidate<C> {
    fn source_failure(
        &mut self,
        error: ExecutionError,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        match error {
            ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_) | StorageError::Invalid(_) | StorageError::Runtime { .. },
            )) => {
                self.failure = Some(Failure::Source(AccountedBox::new(
                    error,
                    &AllocationContext::new(account, MemoryKind::Workspace),
                )));
                Ok(())
            }
            error => Err(error),
        }
    }

    fn timestamp(&self) -> Option<i64> {
        let (timestamp, _, histogram) = self.seed.as_ref()?.selected()?.parts();
        (!histogram).then_some(timestamp)
    }
}

pub(crate) struct Range<C: VectorCursor> {
    plan: Plan,
    name_matchers: AccountedVec<Option<Matcher>>,
    members: AccountedVec<Candidate<C>>,
    bases: AccountedVec<(usize, usize)>,
    scope: EvaluationOptions,
    data_bounds: TimeBounds,
    previous_lookup: Option<i64>,
    join_error: Option<(i64, EvaluationError)>,
    pub(crate) notes: AnnotationBuilder,
    selection_error: Option<AccountedBox<EvaluationError>>,
}

pub(crate) fn open<'r, 'q: 'r, Q: QueryProvider + 'q>(
    call: (NodeId, &ParsedExpression, &Prepared),
    catalog: &'r Catalog<'q, Q>,
    scope: EvaluationOptions,
    data_bounds: TimeBounds,
    control: &Control,
    account: &'r QueryAccounting,
) -> Result<Range<<SelectedSeries<'q, Q> as Series>::Vector<'r>>, ExecutionError> {
    let (mut plan, name_matchers) = Plan::setup(
        AccountedVec::new(account, MemoryKind::Workspace),
        call,
        control,
        account,
    )?;
    let mut matchers = AccountedVec::new(account, MemoryKind::Workspace);
    plan.append_matchers(&name_matchers, &mut matchers, control, account)?;
    let request = selection_request(plan.reference, scope, &matchers, account);
    let (roster, notes, selection_error) = match catalog
        .range_info(call.0, request, control, account)
    {
        Ok((roster, notes)) => (roster, notes, None),
        Err(
            error @ EvaluationError::Storage(
                StorageError::Provider(_) | StorageError::Invalid(_) | StorageError::Runtime { .. },
            ),
        ) => (
            &[][..],
            AnnotationBuilder::new(account),
            Some(AccountedBox::new(
                error,
                &AllocationContext::new(account, MemoryKind::Workspace),
            )),
        ),
        Err(error) => return Err(error.into()),
    };
    let mut members = AccountedVec::new(account, MemoryKind::Workspace);
    let mut hashes = AccountedVec::new(account, MemoryKind::Workspace);
    // Go concatenates the three disjoint selections in this order. Within each, the
    // stable-catalog subsequence contract preserves the provider's series order.
    for pattern in 1..=3 {
        for series in roster.iter() {
            control.check()?;
            let views = series.value.label_views_checked(account, control)?;
            let has = |name: &[u8]| {
                views
                    .iter()
                    .any(|label| label.name == name && !label.value.is_empty())
            };
            let presence = u8::from(has(IDS[1])) | (u8::from(has(IDS[0])) << 1);
            if pattern != presence {
                continue;
            }
            let labels =
                OwnedLabels::copy_from_checked(&views, account, MemoryKind::Workspace, control)?;
            let hash = label_hash::full(&labels, control, account)?;
            hashes.push(hash);
            let i = plan.info.len();
            plan.info.push(InfoRow {
                labels,
                hash,
                signature: 0,
            });
            plan.bind_signature(i, i, control, account)?;
            let mut candidate = Candidate {
                reader: None,
                seed: None,
                presence,
                eligible: false,
                alias: false,
                units: 0,
                unused: 0,
                failure: None,
                tie: None,
            };
            if data_bounds.start_ms <= data_bounds.end_ms {
                match open_cursor(&series.value, data_bounds, control, account) {
                    Ok(reader) => candidate.reader = Some(reader),
                    Err(error) => candidate.source_failure(error.into(), account)?,
                }
            }
            members.push(candidate);
        }
    }
    let aliases = crate::plan::descriptors::MergeGuard::new(hashes, control, account)?;
    for (row, member) in plan.info.iter().zip(&mut members) {
        member.alias = aliases.checks(row.hash, control, account)?;
    }
    Ok(Range {
        plan,
        name_matchers,
        members,
        bases: AccountedVec::new(account, MemoryKind::Workspace),
        scope,
        data_bounds,
        previous_lookup: None,
        join_error: None,
        notes,
        selection_error,
    })
}

impl<C: VectorCursor> Range<C> {
    pub(crate) fn observe_base(
        &mut self,
        ordinal: usize,
        drop_name: bool,
        labels: impl FnOnce() -> Result<OwnedLabels, ExecutionError>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let Err(slot) = self.bases.binary_search_by_key(&ordinal, |&(id, _)| id) else {
            return Ok(());
        };
        let labels = labels()?;
        let hash = label_hash::full(&labels, control, account)?;
        let name = labels.get_checked(NAME, account, control)?;
        let mut ignore = true;
        for matcher in self.name_matchers.iter().flatten() {
            ignore &= matcher.matches_with(name, Some(account), Some(control))?;
        }
        if ignore {
            self.plan.ignore.push(hash);
        }
        let position = self.plan.rows.len();
        let mut owner = position;
        for (i, row) in self.plan.rows.iter().enumerate() {
            control.check()?;
            if row.hash == hash && row.ordinal > ordinal {
                owner = self.plan.base_owners[i];
            }
        }
        self.plan.rows.push(Descriptor {
            labels,
            ordinal,
            hash,
            drop_name,
            kinds: 0,
        });
        self.plan.base_owners.push(owner);
        for (i, row) in self.plan.rows.iter().enumerate() {
            control.check()?;
            if row.hash == hash {
                self.plan.base_owners[i] = owner;
            }
        }
        self.bases.insert(slot, (ordinal, position));
        Ok(())
    }

    pub(crate) fn advance(&mut self, time: i64, row: &mut Row<'_>) -> Result<(), ExecutionError> {
        let (control, account) = (row.control, row.account);
        let mut window = info_window(
            EvaluationOptions {
                time_ms: time,
                ..self.scope
            },
            self.plan.reference,
            self.data_bounds,
        );
        // The root has already visited the earlier lookups and owns their projected seed.
        window.data_bounds.end_ms = window.data_bounds.end_ms.min(window.lookup_ms);
        let moved = self.previous_lookup != Some(window.lookup_ms);
        let mut kind =
            Plain(|value: SampleValueRef<'_>| Ok(!matches!(value, SampleValueRef::Float(_))));
        for i in 0..self.members.len() {
            control.check()?;
            let member = &mut self.members[i];
            if member.failure.is_some() {
                continue;
            }
            if moved && let Some(reader) = member.reader.as_mut() {
                let prior = self.previous_lookup.zip(member.seed.take());
                match visit_once_row(reader, window, row, &mut kind, prior) {
                    Ok(seed) => member.seed = Some(seed),
                    Err(error) => {
                        member.source_failure(error, account)?;
                        continue;
                    }
                }
            }
            if let Some(point) = member.seed.as_ref().and_then(ProjectedSeed::selected) {
                if *point.parts().2 {
                    member.failure = Some(Failure::Histogram);
                } else {
                    let first = member.units == 0;
                    crate::base::statistics::add_units(&mut member.units, 1, account);
                    member.unused = member.unused.saturating_add(account.reads_unused().into());
                    if first && member.alias {
                        let hash = self.plan.info[i].hash;
                        // Go's hash-only signature owner is the last productive catalog ordinal.
                        let mut owner = i;
                        for (j, other) in self.plan.info.iter().enumerate().skip(i + 1) {
                            control.check()?;
                            if other.hash == hash && self.members[j].units > 0 {
                                owner = j;
                            }
                        }
                        for j in 0..self.plan.info.len() {
                            control.check()?;
                            if self.plan.info[j].hash == hash {
                                self.plan.bind_signature(j, owner, control, account)?;
                            }
                        }
                    }
                }
            }
        }
        self.previous_lookup = Some(window.lookup_ms);
        Ok(())
    }

    pub(crate) fn join(
        &mut self,
        time: i64,
        ordinals: impl ExactSizeIterator<Item = usize>,
        control: &Control,
        account: &QueryAccounting,
        mut emit: impl FnMut(Option<(OwnedLabels, u64)>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        if ordinals.len() == 0 {
            return Ok(());
        }
        let mut step = Step::new(&self.plan, account);
        for (i, member) in self.members.iter_mut().enumerate() {
            control.check()?;
            if let Some(timestamp) = member.timestamp()
                && let Some((existing, timestamp)) = step.choose(i, timestamp, control, account)?
                && member.tie.is_none()
            {
                member.tie = Some(AccountedBox::new(
                    Tie {
                        tick: time,
                        existing,
                        timestamp,
                    },
                    &AllocationContext::new(account, MemoryKind::Workspace),
                ));
            }
        }
        for ordinal in ordinals {
            control.check()?;
            let slot = self
                .bases
                .binary_search_by_key(&ordinal, |&(id, _)| id)
                .expect("productive info base");
            let index = self.bases[slot].1;
            match step.output_labels(index, control, account) {
                Ok(labels) => emit(labels)?,
                Err(error @ EvaluationError::Runtime(_)) => {
                    self.join_error.get_or_insert((time, error));
                    emit(None)?;
                }
                Err(error) => return Err(error.into()),
            }
        }
        if let Err(error) = step.check_duplicates() {
            self.join_error.get_or_insert((time, error));
        }
        Ok(())
    }

    /// `finish` then returns this error or one that precedes it.
    pub(crate) fn join_failed(&self) -> bool {
        self.join_error.is_some()
    }

    /// Candidate type errors precede all joins. Only a selected candidate contributes
    /// its float prefix to Go's series-major count on a failure.
    pub(crate) fn finish(
        &mut self,
        units: &mut u64,
        row: &Row<'_>,
    ) -> Result<bool, ExecutionError> {
        let (control, account) = (row.control, row.account);
        let mut earliest: Option<(i64, usize, Tie)> = None;
        let mut any_reached = false;
        // A computed identifying regexp can itself fail (for example on invalid UTF-8).
        // Go builds every group's sorted pattern before it evaluates any info samples.
        for pattern in 1..=3 {
            let Some(matchers) = self.plan.identifying_matchers(pattern, control, account)? else {
                continue;
            };
            any_reached = true;
            for (info, candidate) in self.plan.info.iter().zip(&mut self.members) {
                control.check()?;
                if candidate.presence != pattern {
                    continue;
                }
                let mut selected = true;
                for matcher in matchers.iter().flatten() {
                    let value = info.labels.get_checked(&matcher.name, account, control)?;
                    selected &= matcher.matches_with(value, Some(account), Some(control))?;
                }
                candidate.eligible = selected;
            }
        }
        if any_reached && let Some(error) = self.selection_error.take() {
            return Err(error.into_inner().into());
        }
        for (i, member) in self.members.iter_mut().enumerate() {
            control.check()?;
            if let Some(mut reader) = member.reader.take()
                && let Err(error) = reader.close(row)
                && member.failure.is_none()
            {
                member.source_failure(error, account)?;
            }
            if !member.eligible {
                continue;
            }
            crate::base::statistics::add_units(units, member.units, account);
            row.samples_read(member.units - u64::from(member.unused));
            match member.failure.take() {
                Some(Failure::Histogram) => {
                    return Err(
                        info_type_error(&self.plan.info[i].labels, control, account)?.into(),
                    );
                }
                Some(Failure::Source(error)) => return Err(error.into_inner()),
                None => {}
            }
            if let Some(tie) = member.tie.as_deref()
                && earliest.is_none_or(|(t, ..)| tie.tick < t)
            {
                earliest = Some((tie.tick, i, *tie));
            }
        }
        if let Some((time, new, tie)) = earliest
            && self
                .join_error
                .as_ref()
                .is_none_or(|(other, _)| time <= *other)
        {
            return Err(self
                .plan
                .tie_error(tie.existing, new, tie.timestamp, control, account)?
                .into());
        }
        if let Some((_, error)) = self.join_error.take() {
            return Err(error.into());
        }
        Ok(any_reached)
    }

    pub(crate) fn sync_resources(&mut self) {
        for member in &mut self.members {
            if let Some(reader) = &mut member.reader {
                reader.sync_resources();
            }
        }
    }
}
