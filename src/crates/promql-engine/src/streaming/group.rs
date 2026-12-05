// SPDX-License-Identifier: GPL-3.0-or-later
//! A group becomes ready when each member has examined its tick, including empty input.
use super::*;
use crate::{
    aggregation::Group,
    evaluator_roster::{GroupDescriptor, group_hash_refs},
    instant_select::{ProjectedSeed, SelectedPoint},
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::{LabelRef, ResourceOwner, SelectorSpan},
    streaming::{SeriesReader, SeriesSource},
};

struct RawSelector {
    span: SelectorSpan,
    seed: Option<ProjectedSeed<ValueParts>>,
}

enum MemberInput {
    Windows {
        windows: MovingWindows,
        captures: OwnedSamples,
    },
    Raw(RawSelector),
}

enum Pending {
    Floats {
        values: AccountedVec<(i64, f64)>,
        samples: OwnedSamples,
    },
    Typed(AccountedVec<(i64, SelectedPoint<ValueParts>)>),
}

enum MemberValue {
    Float(f64),
    Typed(SelectedPoint<ValueParts>),
}

struct Member<'a> {
    group: usize,
    name: &'a [u8],
    first_label: Option<&'a [u8]>,
    through: Option<i64>,
    input: MemberInput,
    pending: Pending,
    head: usize,
    logical: u64,
}

impl Member<'_> {
    fn finish_before(
        &mut self,
        ordinal: usize,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let plan = run.plan;
        let MemberInput::Windows { windows, captures } = &mut self.input else {
            unreachable!("raw selector has no moving windows")
        };
        let pending = &mut self.pending;
        let logical = &mut self.logical;
        windows.finish_before(
            time,
            plan.schedule,
            run.control,
            captures,
            run.account,
            &mut |t, v, units, notes| {
                run.window_notes(notes, self.name)?;
                let before = run.progress.units();
                let produced = run.value(ordinal, t, v, units, self.name, self.first_label, |_| {
                    Ok(Bytes::Borrowed(self.name))
                });
                crate::statistics::add_units(
                    logical,
                    run.progress.units().saturating_sub(before),
                    run.account,
                );
                let Some(value) = produced? else {
                    return Ok(());
                };
                let SampleValueRef::Float(value) = value.as_ref() else {
                    unreachable!("prepared group requires float results")
                };
                if discard_pending {
                    return Ok(());
                }
                let Pending::Floats { values, samples } = pending else {
                    unreachable!("moving-window pending floats")
                };
                values.push((t, value));
                samples.resize((values.len() - self.head) as u64);
                Ok(())
            },
        )
    }

    fn receive(
        &mut self,
        ordinal: usize,
        sample: SampleRef<'_>,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        self.finish_before(ordinal, sample.time_ms, discard_pending, run)?;
        let MemberInput::Windows { windows, captures } = &mut self.input else {
            unreachable!("raw selector has no moving windows")
        };
        windows.receive(
            &sample,
            run.plan.tick_bounds(),
            run.plan.schedule,
            run.control,
            captures,
            &mut run.work,
        )
    }

    fn examined(
        &mut self,
        ordinal: usize,
        through: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        if self.through.is_some_and(|old| through < old) {
            return Err(StorageError::Invalid("group member moved backwards").into());
        }
        if matches!(&self.input, MemberInput::Windows { .. }) {
            self.finish_before(ordinal, through + 1, discard_pending, run)?;
        }
        self.through = Some(through);
        Ok(())
    }

    fn restore_pending_raw(&mut self) {
        let MemberInput::Raw(raw) = &mut self.input else {
            unreachable!("moving-window member has no selector seed")
        };
        if raw.seed.is_some() {
            return;
        }
        let Some(time) = self.through else {
            return;
        };
        let Pending::Typed(values) = &mut self.pending else {
            unreachable!("raw selector pending typed values")
        };
        assert_eq!(values.len(), 1, "one unconsumed raw tick");
        let (pending_time, point) = values.pop().expect("checked pending raw tick");
        assert_eq!(pending_time, time);
        raw.seed = Some(ProjectedSeed::new(time, Some(point)));
    }

    fn push_raw(&mut self, time: i64, point: SelectedPoint<ValueParts>) {
        let Pending::Typed(values) = &mut self.pending else {
            unreachable!("raw selector pending typed values")
        };
        values.push((time, point));
    }

    fn restore_raw(&mut self, time: i64, point: Option<SelectedPoint<ValueParts>>) {
        let MemberInput::Raw(raw) = &mut self.input else {
            unreachable!("moving-window member has no selector seed")
        };
        debug_assert!(raw.seed.is_none());
        raw.seed = Some(ProjectedSeed::new(time, point));
    }

    fn take(&mut self, time: i64) -> Option<MemberValue> {
        match &mut self.pending {
            Pending::Floats { values, samples } => {
                let &(t, value) = values.get(self.head)?;
                debug_assert!(t >= time);
                if t != time {
                    return None;
                }
                self.head += 1;
                samples.resize((values.len() - self.head) as u64);
                if self.head >= values.len() - self.head {
                    // Reuse the page's worth of completed results without retaining drained prefixes.
                    values.drain(..self.head);
                    self.head = 0;
                }
                Some(MemberValue::Float(value))
            }
            Pending::Typed(values) => {
                let t = values.first().map(|(t, _)| *t)?;
                debug_assert!(t >= time);
                if t != time {
                    return None;
                }
                Some(MemberValue::Typed(values.remove(0).1))
            }
        }
    }
}

struct Reduction<'a, Source> {
    outer: Option<subquery::Consumer<'a, Source>>,
    descriptors: &'a [GroupDescriptor],
    groups: AccountedVec<Group<'a>>,
    operator: TokenKind,
    root: NodeId,
    next_tick: Option<i64>,
    waiting: usize,
}

impl<Source: crate::streaming::SeriesSource> Reduction<'_, Source> {
    fn ready<S: OutputSink>(
        &mut self,
        members: &mut [Member<'_>],
        run: &mut FoldRun<'_>,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        while let Some(time) = self.next_tick {
            while let Some(member) = members.get(self.waiting) {
                if member.through.is_none_or(|t| t < time) {
                    return Ok(());
                }
                self.waiting += 1;
            }
            // Storage can return pages in extent order. Floating addition uses provider roster order.
            for member in members.iter_mut() {
                run.control.check()?;
                let Some(value) = member.take(time) else {
                    continue;
                };
                let drop_name = run.plan.projection != LabelProjection::All;
                let annotation = match value {
                    MemberValue::Float(value) => self.groups[member.group].add(
                        self.operator,
                        &OwnedValue::Float(value),
                        drop_name,
                        run.control,
                        run.account,
                    )?,
                    MemberValue::Typed(point) => {
                        let (_, _, value) = point.parts();
                        let annotation = self.groups[member.group].add(
                            self.operator,
                            value,
                            drop_name,
                            run.control,
                            run.account,
                        )?;
                        member.restore_raw(time, Some(point));
                        annotation
                    }
                };
                if matches!(run.plan.operator, Operator::Raw)
                    && let Some(kind) = annotation
                {
                    run.group_annotation(self.root, kind, member.name)?;
                }
            }
            if let Some(outer) = &mut self.outer {
                outer.finish_before(time, sink)?;
            }
            for (i, group) in self.groups.iter_mut().enumerate() {
                if !group.seen {
                    if let Some(outer) = &mut self.outer {
                        outer.receive(i, time, None)?;
                    }
                    continue;
                }
                let done = std::mem::replace(group, Group::new(&self.descriptors[i], i));
                let (sample, annotation) =
                    done.finish(self.operator, time, run.control, run.account)?;
                if matches!(run.plan.operator, Operator::Raw)
                    && let Some(kind) = annotation
                {
                    run.group_annotation(self.root, kind, b"")?;
                }
                let Some(sample) = sample else {
                    if let Some(outer) = &mut self.outer {
                        outer.receive(i, time, None)?;
                    }
                    continue;
                };
                if let Some(outer) = &mut self.outer {
                    let OwnedValue::Float(value) = sample.value else {
                        unreachable!("float group")
                    };
                    outer.receive(i, time, Some(value))?;
                    continue;
                }
                let labels = sample
                    .labels
                    .as_ref()
                    .views_checked(run.account, run.control)?;
                scheduled_output::emit_point(
                    sink,
                    i,
                    &labels,
                    SampleRef {
                        time_ms: time,
                        start_time_ms: 0,
                        value: sample.value.as_ref(),
                    },
                    run.control,
                    run.account,
                )?;
                run.account.output(1);
            }
            if let Some(outer) = &mut self.outer {
                outer.finish_before(time + 1, sink)?;
            }
            self.waiting = 0;
            self.next_tick = time
                .checked_add(run.plan.schedule.step_ms)
                .filter(|t| *t <= run.plan.last);
        }
        Ok(())
    }
}

fn group_error_bypasses_arbiter(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(EvaluationError::Interrupted(_))
            | ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Interrupted(_)))
            | ExecutionError::Sink(_)
            | ExecutionError::Internal
    )
}

impl Plan {
    fn advance_raw_member<S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_>,
        reader: &mut SeriesReader<'_, S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        while member.through.is_none_or(|old| old < time) {
            let tick = match member.through {
                None => self.first,
                Some(previous) => previous
                    .checked_add(self.schedule.step_ms)
                    .filter(|tick| *tick <= time)
                    .ok_or(StorageError::Invalid("invalid raw selector drain schedule"))?,
            };
            let (span, seed) = {
                let MemberInput::Raw(raw) = &mut member.input else {
                    unreachable!("raw selector member")
                };
                (raw.span, raw.seed.take())
            };
            let window = crate::instant_select::InstantWindow::for_selector(
                tick,
                tick,
                self.schedule.step_ms,
                self.schedule.width,
                span,
                TimeBounds {
                    start_ms: reader.bounds().start_ms,
                    end_ms: tick,
                },
                false,
            );
            let selected = crate::instant_select::visit_once(
                &mut *reader,
                window,
                run.control,
                run.account,
                crate::streaming::selector::FullValue,
                seed,
            )?;
            let before = run.progress.units();
            if let Some(point) = &selected {
                let (_, _, value) = point.parts();
                run.value(
                    ordinal,
                    tick,
                    Some(value.as_ref()),
                    point.units(),
                    member.name,
                    member.first_label,
                    |_| Ok(Bytes::Borrowed(member.name)),
                )?;
            } else {
                run.value(
                    ordinal,
                    tick,
                    None,
                    0,
                    member.name,
                    member.first_label,
                    |_| Ok(Bytes::Borrowed(member.name)),
                )?;
            }
            crate::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            match selected {
                Some(point) if discard_pending => member.restore_raw(tick, Some(point)),
                Some(point) => member.push_raw(tick, point),
                None => member.restore_raw(tick, None),
            }
            member.examined(ordinal, tick, discard_pending, run)?;
        }
        Ok(())
    }

    fn advance_group_member<S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_>,
        reader: &mut SeriesReader<'_, S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        if matches!(self.operator, Operator::Raw) {
            if discard_pending {
                member.restore_pending_raw();
            }
            return self.advance_raw_member(ordinal, member, reader, time, discard_pending, run);
        }
        let bounds = reader.bounds();
        while member.through.is_none_or(|t| t < time) {
            let through = reader.advance_window_page(self.last, run.control, |s, _| {
                member.receive(ordinal, s, discard_pending, run)
            })?;
            reader.release_through(through, run.control)?;
            member.examined(
                ordinal,
                if through == bounds.end_ms {
                    self.last
                } else {
                    through
                },
                discard_pending,
                run,
            )?;
        }
        Ok(())
    }

    fn arbitrate_group_failure<S: SeriesSource>(
        &self,
        mut error: ExecutionError,
        ordinal: usize,
        members: &mut [Member<'_>],
        readers: &mut [SeriesReader<'_, S>],
        run: &mut FoldRun<'_>,
    ) -> ExecutionError {
        if group_error_bypasses_arbiter(&error) {
            return error;
        }
        let mut winner = ordinal;
        for earlier in 0..ordinal {
            // Only an existing failure permits this work; never publish or retain its new rows.
            if let Err(earlier_error) = self.advance_group_member(
                earlier,
                &mut members[earlier],
                &mut readers[earlier],
                self.last,
                true,
                run,
            ) {
                winner = earlier;
                error = earlier_error;
                break;
            }
        }
        if self.outer.is_none() && !group_error_bypasses_arbiter(&error) {
            let mut logical = 0;
            for member in &members[..=winner] {
                crate::statistics::add_units(&mut logical, member.logical, run.account);
            }
            run.account.queryable_samples(logical);
        }
        error
    }

    pub(super) fn run_group<Q: QueryProvider, S: OutputSink>(
        &self,
        root: NodeId,
        catalog: &Catalog<'_, Q>,
        bounds: TimeBounds,
        run: &mut FoldRun<'_>,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        let (control, account) = (run.control, run.account);
        let typed_trim = !self.maps.iter().copied().any(Map::needs_tick_diagnostics);
        let Expr::Aggregate {
            operator,
            grouping,
            without,
            ..
        } = &run.compiled.expression.arena[root].expression
        else {
            unreachable!()
        };
        catalog.with_roster(self.selector, |roster| {
            if roster.is_empty() {
                return Ok(());
            }
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut members = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
            let mut descriptors =
                AccountedVec::<GroupDescriptor>::new(account, MemoryKind::Workspace);
            let mut projected = AccountedVec::<LabelRef<'_>>::new(account, MemoryKind::Workspace);
            for row in roster {
                control.check()?;
                let series = &row.value;
                let (name, labels) = projected_labels(series, self.projection, control, account)?;
                let hash =
                    group_hash_refs(&labels, grouping.as_deref(), *without, control, account)?;
                projected.clear();
                for label in &*labels {
                    if crate::binary_labels::keep_name(
                        label.name,
                        grouping.as_deref(),
                        *without,
                        control,
                        account,
                    )? {
                        projected.push(*label);
                    }
                }
                let index = crate::evaluator_roster::group_position(
                    &descriptors,
                    hash,
                    |g| g.hash,
                    control,
                    account,
                )?;
                let group = match index {
                    Some(i) => {
                        let group = &descriptors[i];
                        if group.labels.0.len() != projected.len()
                            || !group
                                .labels
                                .0
                                .iter()
                                .zip(projected.iter())
                                .all(|(a, b)| &*a.name == b.name && &*a.value == b.value)
                        {
                            return Err(EvaluationError::Unsupported(
                                "streaming group has colliding raw label keys",
                            )
                            .into());
                        }
                        i
                    }
                    None => {
                        // Direct aggregation publishes normalized labels. An outer function checks its own projection.
                        if self.outer.is_none() {
                            for existing in descriptors.iter() {
                                control.check()?;
                                let a = existing.labels.0.iter().filter(|l| !l.value.is_empty());
                                let b = projected.iter().filter(|l| !l.value.is_empty());
                                if a.map(|l| (&*l.name, &*l.value))
                                    .eq(b.map(|l| (l.name, l.value)))
                                {
                                    return Err(EvaluationError::Unsupported(
                                        "streaming groups have overlapping output labels",
                                    )
                                    .into());
                                }
                            }
                        }
                        let i = descriptors.len();
                        descriptors.push(GroupDescriptor {
                            hash,
                            labels: OwnedLabels::copy_from_checked(
                                &projected,
                                account,
                                MemoryKind::Workspace,
                                control,
                            )?,
                            whole_drop_name: None,
                        });
                        i
                    }
                };
                let (input, pending) = match self.operator {
                    Operator::Window(window) => (
                        MemberInput::Windows {
                            windows: self.open_windows(window, typed_trim, account),
                            captures: OwnedSamples::new(account, 0),
                        },
                        Pending::Floats {
                            values: AccountedVec::new(account, MemoryKind::Workspace),
                            samples: OwnedSamples::new(account, 0),
                        },
                    ),
                    Operator::Raw => (
                        MemberInput::Raw(RawSelector {
                            span: series.native_selector_span(),
                            seed: None,
                        }),
                        Pending::Typed(AccountedVec::new(account, MemoryKind::Workspace)),
                    ),
                    Operator::Single(_) | Operator::Numeric(_) => {
                        unreachable!("stored or numeric window is not grouped")
                    }
                };
                members.push(Member {
                    group,
                    name,
                    first_label: (series.label_count() > 0).then(|| series.label(0).name),
                    through: None,
                    input,
                    pending,
                    head: 0,
                    logical: 0,
                });
            }
            let mut groups = AccountedVec::with_capacity_in(descriptors.len(), Some(&workspace));
            for (i, d) in descriptors.iter().enumerate() {
                groups.push(Group::new(d, i));
            }
            let slot = std::cell::Cell::new(None);
            let outer = self
                .outer
                .map(|spec| {
                    spec.open(
                        TimeBounds {
                            start_ms: self.first,
                            end_ms: self.last,
                        },
                        &slot,
                        &descriptors,
                        run.scope,
                        control,
                        account,
                    )
                })
                .transpose()?;
            let mut reduction = Reduction {
                outer,
                descriptors: &descriptors,
                groups,
                operator: *operator,
                root,
                next_tick: Some(self.first),
                waiting: 0,
            };
            let result: Result<(), ExecutionError> = (|| {
                #[cfg(feature = "qualification")]
                if matches!(self.operator, Operator::Window(_))
                    && self.walk_native(
                        catalog.query(),
                        roster,
                        bounds,
                        &mut members,
                        &mut reduction,
                        run,
                        sink,
                    )?
                {
                    return Ok(());
                }
                let mut readers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
                for (ordinal, row) in roster.iter().enumerate() {
                    control.check()?;
                    let reader_bounds = if matches!(self.operator, Operator::Raw) {
                        row.value
                            .native_selector_span()
                            .read_bounds(bounds, self.schedule.width)
                    } else {
                        bounds
                    };
                    match crate::streaming::open_cursor(&row.value, reader_bounds, control, account)
                    {
                        Ok(reader) => readers.push(reader),
                        Err(error) => {
                            return Err(self.arbitrate_group_failure(
                                error.into(),
                                ordinal,
                                &mut members,
                                &mut readers,
                                run,
                            ));
                        }
                    }
                }
                while let Some(time) = reduction.next_tick {
                    for ordinal in 0..members.len() {
                        if let Err(error) = self.advance_group_member(
                            ordinal,
                            &mut members[ordinal],
                            &mut readers[ordinal],
                            time,
                            false,
                            run,
                        ) {
                            return Err(self.arbitrate_group_failure(
                                error,
                                ordinal,
                                &mut members,
                                &mut readers,
                                run,
                            ));
                        }
                    }
                    reduction.ready(&mut members, run, sink)?;
                }
                Ok(())
            })();
            for member in members.iter() {
                if let MemberInput::Windows { windows, .. } = &member.input {
                    account.samples_read(windows.read_units(account));
                }
            }
            catalog.query().forward_range_work(
                run.work.folds,
                run.work.max_windows,
                run.work.max_resets,
            );
            result?;
            if let Some(outer) = &mut reduction.outer {
                let last = self.outer.expect("computed group consumer").last;
                outer.finish_before(last + 1, sink)?;
                catalog.query().forward_range_work(
                    outer.work.folds,
                    outer.work.max_windows,
                    outer.work.max_resets,
                );
            }
            Ok(())
        })
    }

    #[cfg(feature = "qualification")]
    #[allow(clippy::too_many_arguments)]
    fn walk_native<Q: QueryProvider, S: Series, O: OutputSink>(
        &self,
        query: &Q,
        roster: &[ResourceOwner<S>],
        bounds: TimeBounds,
        members: &mut [Member<'_>],
        reduction: &mut Reduction<'_, impl crate::streaming::SeriesSource>,
        run: &mut FoldRun<'_>,
        sink: &mut O,
    ) -> Result<bool, ExecutionError> {
        // A native group drains a fixed interval for every member. A trailing partial step
        // needs each member to stop at its own exact sample or first successor.
        if roster.len() < 2 || !query.has_forward_group() || bounds.end_ms != self.last {
            return Ok(false);
        }
        let mut requests = AccountedVec::new(run.account, MemoryKind::Workspace);
        let mut previous = AccountedVec::new(run.account, MemoryKind::Workspace);
        for row in roster {
            run.control.check()?;
            let series = row.value.qualification_handle();
            if series.is_null() {
                return Ok(false);
            }
            requests.push_with_capacity_hint(
                crate::storage::NativeReadMember {
                    series,
                    start_ms: bounds.start_ms,
                    end_ms: bounds.end_ms,
                },
                roster.len(),
            );
            previous.push_with_capacity_hint(None, roster.len());
        }
        if !query.set_forward_range(self.first, self.schedule.step_ms, self.schedule.width) {
            return Ok(false);
        }
        let walked = query.walk_forward_group(
            &requests,
            run.control,
            |index, page, through| -> Result<_, ExecutionError> {
                let member = &mut members[index];
                if let Some(page) = page {
                    let mut stride = crate::storage::ControlStride::new(run.control);
                    for slot in 0..page.len() {
                        let sample = page.sample(slot);
                        crate::storage::validate_walk_sample::<ExecutionError>(
                            sample,
                            bounds,
                            bounds.start_ms,
                            None,
                            &mut previous[index],
                            &mut stride,
                            run.account,
                        )?;
                        if sample.time_ms > through
                            || member.through.is_some_and(|last| sample.time_ms <= last)
                        {
                            return Err(StorageError::Invalid(
                                "sample outside group member progress",
                            )
                            .into());
                        }
                        member.receive(index, sample, false, run)?;
                    }
                }
                member.examined(
                    index,
                    if through == bounds.end_ms {
                        self.last
                    } else {
                        through
                    },
                    false,
                    run,
                )?;
                if index == reduction.waiting {
                    reduction.ready(members, run, sink)?;
                }
                Ok(if reduction.next_tick.is_none() {
                    std::ops::ControlFlow::Break(())
                } else {
                    std::ops::ControlFlow::Continue(())
                })
            },
        );
        query.set_forward_range(0, 0, 0);
        let walked = walked?;
        if walked && reduction.next_tick.is_some() {
            return Err(StorageError::Invalid("group ended before all members").into());
        }
        Ok(walked)
    }
}
