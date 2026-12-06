// SPDX-License-Identifier: GPL-3.0-or-later
//! A group becomes ready when each member has examined its tick, including empty input.
use super::*;
use crate::{
    aggregation::Group,
    evaluator_roster::{GroupDescriptor, group_hash_refs},
    instant_select::ProjectedSeed,
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::{LabelRef, ResourceOwner, SelectorSpan},
    streaming::{SeriesReader, SeriesSource},
};

struct RawSelector {
    widest_ms: i64,
    seed: Option<ProjectedSeed<ValueParts>>,
}

struct WindowInput {
    windows: MovingWindows,
    captures: OwnedSamples,
}

struct FloatPending {
    values: AccountedVec<(i64, f64)>,
    samples: OwnedSamples,
    head: usize,
}

struct WindowState<'a> {
    pending: FloatPending,
    first_label: Option<&'a [u8]>,
}

enum Contribution {
    Missing,
    Added(Option<AnnotationKind>),
}

trait MemberInput: Sized {
    type Config: Copy;
    type State<'a>;

    fn open<'a>(
        config: Self::Config,
        plan: &Plan,
        series: &'a impl Series,
        typed_trim: bool,
        account: &QueryAccounting,
    ) -> (Self, Self::State<'a>);
    fn reader_bounds(series: &impl Series, bounds: TimeBounds, width: i64) -> TimeBounds;
    fn advance<S: SeriesSource>(
        plan: &Plan,
        ordinal: usize,
        member: &mut Member<'_, Self>,
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError>;
    fn before_examined(
        _member: &mut Member<'_, Self>,
        _ordinal: usize,
        _through: i64,
        _discard_pending: bool,
        _run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        Ok(())
    }
    fn contribute(
        member: &mut Member<'_, Self>,
        time: i64,
        operator: TokenKind,
        group: &mut Group<'_>,
        drop_name: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Contribution, StorageError>;
    fn account_reads(&self, _account: &QueryAccounting) {}
    #[cfg(feature = "qualification")]
    fn try_native<Q, S, R, O>(
        _plan: &Plan,
        _query: &Q,
        _roster: &[ResourceOwner<S, <S as Series>::Owner>],
        _bounds: TimeBounds,
        _members: &mut [Member<'_, Self>],
        _reduction: &mut Reduction<'_, R>,
        _run: &mut FoldRun<'_>,
        _sink: &mut O,
    ) -> Result<bool, ExecutionError>
    where
        Q: QueryProvider,
        S: Series,
        R: SeriesSource,
        O: OutputSink,
    {
        Ok(false)
    }
}

struct Member<'a, I: MemberInput> {
    group: usize,
    name: &'a [u8],
    through: Option<i64>,
    input: I,
    state: I::State<'a>,
    logical: u64,
}

impl MemberInput for WindowInput {
    type Config = WindowOperator;
    type State<'a> = WindowState<'a>;

    fn open<'a>(
        config: Self::Config,
        plan: &Plan,
        series: &'a impl Series,
        typed_trim: bool,
        account: &QueryAccounting,
    ) -> (Self, Self::State<'a>) {
        (
            Self {
                windows: plan.open_windows(config, typed_trim, account),
                captures: OwnedSamples::new(account, 0),
            },
            WindowState {
                pending: FloatPending {
                    values: AccountedVec::new(account, MemoryKind::Workspace),
                    samples: OwnedSamples::new(account, 0),
                    head: 0,
                },
                first_label: (series.label_count() > 0).then(|| series.label(0).name),
            },
        )
    }
    fn reader_bounds(_series: &impl Series, bounds: TimeBounds, _width: i64) -> TimeBounds {
        bounds
    }
    fn advance<S: SeriesSource>(
        plan: &Plan,
        ordinal: usize,
        member: &mut Member<'_, Self>,
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        plan.advance_window_member(ordinal, member, reader, time, discard_pending, run)
    }
    fn before_examined(
        member: &mut Member<'_, Self>,
        ordinal: usize,
        through: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        member.finish_before(ordinal, through + 1, discard_pending, run)
    }
    fn contribute(
        member: &mut Member<'_, Self>,
        time: i64,
        operator: TokenKind,
        group: &mut Group<'_>,
        drop_name: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Contribution, StorageError> {
        let Some(value) = member.state.pending.take(time) else {
            return Ok(Contribution::Missing);
        };
        Ok(Contribution::Added(group.add(
            operator,
            &OwnedValue::Float(value),
            drop_name,
            control,
            account,
        )?))
    }
    fn account_reads(&self, account: &QueryAccounting) {
        account.samples_read(self.windows.read_units(account));
    }
    #[cfg(feature = "qualification")]
    fn try_native<Q, S, R, O>(
        plan: &Plan,
        query: &Q,
        roster: &[ResourceOwner<S, <S as Series>::Owner>],
        bounds: TimeBounds,
        members: &mut [Member<'_, Self>],
        reduction: &mut Reduction<'_, R>,
        run: &mut FoldRun<'_>,
        sink: &mut O,
    ) -> Result<bool, ExecutionError>
    where
        Q: QueryProvider,
        S: Series,
        R: SeriesSource,
        O: OutputSink,
    {
        plan.walk_native(query, roster, bounds, members, reduction, run, sink)
    }
}

impl MemberInput for RawSelector {
    type Config = ();
    type State<'a> = ();

    fn open<'a>(
        _config: Self::Config,
        _plan: &Plan,
        series: &'a impl Series,
        _typed_trim: bool,
        _account: &QueryAccounting,
    ) -> (Self, Self::State<'a>) {
        let raw = Self {
            widest_ms: series.native_selector_span().widest_ms,
            seed: None,
        };
        let _ = (series.label_count() > 0).then(|| series.label(0).name);
        (raw, ())
    }
    fn reader_bounds(series: &impl Series, bounds: TimeBounds, width: i64) -> TimeBounds {
        series.native_selector_span().read_bounds(bounds, width)
    }
    fn advance<S: SeriesSource>(
        plan: &Plan,
        ordinal: usize,
        member: &mut Member<'_, Self>,
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        plan.advance_raw_member(ordinal, member, reader, time, discard_pending, run)
    }
    fn contribute(
        member: &mut Member<'_, Self>,
        _time: i64,
        operator: TokenKind,
        group: &mut Group<'_>,
        drop_name: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Contribution, StorageError> {
        let Some(point) = member.input.seed.as_ref().and_then(ProjectedSeed::selected) else {
            return Ok(Contribution::Missing);
        };
        let (_, _, value) = point.parts();
        Ok(Contribution::Added(
            group.add(operator, value, drop_name, control, account)?,
        ))
    }
}

impl Member<'_, WindowInput> {
    fn finish_before(
        &mut self,
        ordinal: usize,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let plan = run.plan;
        let WindowInput { windows, captures } = &mut self.input;
        let pending = &mut self.state.pending;
        let first_label = self.state.first_label;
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
                let produced = run.value(ordinal, t, v, units, self.name, first_label, |_| {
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
                pending.values.push((t, value));
                pending
                    .samples
                    .resize((pending.values.len() - pending.head) as u64);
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
        self.input.windows.receive(
            &sample,
            run.plan.tick_bounds(),
            run.plan.schedule,
            run.control,
            &mut self.input.captures,
            &mut run.work,
        )
    }
}

impl<I: MemberInput> Member<'_, I> {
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
        I::before_examined(self, ordinal, through, discard_pending, run)?;
        self.through = Some(through);
        Ok(())
    }
}

impl Member<'_, RawSelector> {
    fn restore_raw(&mut self, state: ProjectedSeed<ValueParts>) {
        debug_assert!(self.input.seed.is_none());
        self.input.seed = Some(state);
    }
}

impl FloatPending {
    fn take(&mut self, time: i64) -> Option<f64> {
        let &(t, value) = self.values.get(self.head)?;
        debug_assert!(t >= time);
        if t != time {
            return None;
        }
        self.head += 1;
        self.samples.resize((self.values.len() - self.head) as u64);
        if self.head >= self.values.len() - self.head {
            // Reuse the page's worth of completed results without retaining drained prefixes.
            self.values.drain(..self.head);
            self.head = 0;
        }
        Some(value)
    }
}

struct Reduction<'a, Source: crate::streaming::SeriesSource> {
    outer: Option<subquery::Consumer<'a, Source>>,
    descriptors: &'a [GroupDescriptor],
    groups: AccountedVec<Group<'a>>,
    operator: TokenKind,
    root: NodeId,
    next_tick: Option<i64>,
    waiting: usize,
}

impl<Source: crate::streaming::SeriesSource> Reduction<'_, Source> {
    fn ready<I: MemberInput, S: OutputSink>(
        &mut self,
        members: &mut [Member<'_, I>],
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
                let drop_name = run.plan.projection != LabelProjection::All;
                let contribution = I::contribute(
                    member,
                    time,
                    self.operator,
                    &mut self.groups[member.group],
                    drop_name,
                    run.control,
                    run.account,
                )?;
                let Contribution::Added(annotation) = contribution else {
                    continue;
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
        member: &mut Member<'_, RawSelector>,
        reader: &mut SeriesReader<S>,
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
            let widest_ms = member.input.widest_ms;
            let seed = member.input.seed.take().map(|seed| {
                (
                    member
                        .through
                        .expect("raw selector seed requires a completed tick"),
                    seed,
                )
            });
            let window = crate::instant_select::InstantWindow::for_selector(
                tick,
                tick,
                self.schedule.step_ms,
                self.schedule.width,
                SelectorSpan {
                    first_ms: 0,
                    widest_ms,
                },
                TimeBounds {
                    start_ms: reader.bounds().start_ms,
                    end_ms: tick,
                },
                false,
            );
            let state = crate::instant_select::visit_once(
                &mut *reader,
                window,
                run.control,
                run.account,
                crate::streaming::selector::FullValue,
                seed,
            )?;
            let before = run.progress.units();
            if let Some(point) = state.selected() {
                let (_, _, value) = point.parts();
                run.value(
                    ordinal,
                    tick,
                    Some(value.as_ref()),
                    point.units(),
                    member.name,
                    None,
                    |_| Ok(Bytes::Borrowed(member.name)),
                )?;
            } else {
                run.value(ordinal, tick, None, 0, member.name, None, |_| {
                    Ok(Bytes::Borrowed(member.name))
                })?;
            }
            crate::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            member.restore_raw(state);
            member.examined(ordinal, tick, discard_pending, run)?;
        }
        Ok(())
    }

    fn advance_group_member<I: MemberInput, S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_, I>,
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        I::advance(self, ordinal, member, reader, time, discard_pending, run)
    }

    fn advance_window_member<S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_, WindowInput>,
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let bounds = reader.bounds();
        while member.through.is_none_or(|t| t < time) {
            let through =
                reader.advance_window_page(self.last, run.control, run.account, |s, _| {
                    member.receive(ordinal, s, discard_pending, run)
                })?;
            reader.release_through(through, run.control, run.account)?;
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

    fn arbitrate_group_failure<I: MemberInput, S: SeriesSource>(
        &self,
        mut error: ExecutionError,
        ordinal: usize,
        members: &mut [Member<'_, I>],
        readers: &mut [SeriesReader<S>],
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
        match self.operator {
            Operator::Window(window) => {
                self.run_group_with::<WindowInput, Q, S>(root, catalog, bounds, run, sink, window)
            }
            Operator::Raw => {
                self.run_group_with::<RawSelector, Q, S>(root, catalog, bounds, run, sink, ())
            }
            Operator::Single(_) | Operator::Numeric(_) => {
                unreachable!("stored or numeric window is not grouped")
            }
        }
    }

    fn run_group_with<I: MemberInput, Q: QueryProvider, S: OutputSink>(
        &self,
        root: NodeId,
        catalog: &Catalog<'_, Q>,
        bounds: TimeBounds,
        run: &mut FoldRun<'_>,
        sink: &mut S,
        config: I::Config,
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
                let (input, state) = I::open(config, self, series, typed_trim, account);
                members.push(Member {
                    group,
                    name,
                    through: None,
                    input,
                    state,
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
                if I::try_native(
                    self,
                    catalog.query(),
                    roster,
                    bounds,
                    &mut members,
                    &mut reduction,
                    run,
                    sink,
                )? {
                    return Ok(());
                }
                let mut readers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
                for (ordinal, row) in roster.iter().enumerate() {
                    control.check()?;
                    let reader_bounds = I::reader_bounds(&row.value, bounds, self.schedule.width);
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
                member.input.account_reads(account);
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
        roster: &[ResourceOwner<S, <S as Series>::Owner>],
        bounds: TimeBounds,
        members: &mut [Member<'_, WindowInput>],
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

#[cfg(test)]
mod layout_tests {
    use super::*;

    #[test]
    #[cfg(target_pointer_width = "64")]
    fn generic_members_keep_window_state_inline_and_raw_state_empty() {
        assert_eq!(
            std::mem::size_of::<<RawSelector as MemberInput>::State<'static>>(),
            0
        );
        assert_eq!(std::mem::size_of::<WindowInput>(), 176);
        assert_eq!(std::mem::size_of::<FloatPending>(), 72);
        assert_eq!(std::mem::size_of::<WindowState<'static>>(), 88);
        assert_eq!(std::mem::size_of::<RawSelector>(), 80);
        assert_eq!(std::mem::size_of::<ProjectedSeed<ValueParts>>(), 72);
        assert_eq!(
            std::mem::size_of::<Option<ProjectedSeed<ValueParts>>>(),
            std::mem::size_of::<ProjectedSeed<ValueParts>>()
        );
        assert_eq!(
            std::mem::size_of::<crate::instant_select::ResumePoint<ValueParts>>(),
            56
        );
        assert_eq!(std::mem::size_of::<Member<'static, RawSelector>>(), 128);
        assert_eq!(std::mem::size_of::<Member<'static, WindowInput>>(), 320);
        assert_eq!(std::mem::align_of::<Member<'static, WindowInput>>(), 16);
    }
}
