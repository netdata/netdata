// SPDX-License-Identifier: GPL-3.0-or-later
//! A group becomes ready when each member has examined its tick, including empty input.
use super::*;
use crate::{
    aggregation::Group,
    evaluator_roster::{GroupDescriptor, group_hash_refs},
    instant_select::ProjectedSeed,
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::{LabelRef, SelectorSpan},
    streaming::{CursorSource, Row, SeriesReader, SeriesSource, Vector},
};

pub(super) struct RawSelector {
    widest_ms: i64,
    seed: Option<ProjectedSeed<ValueParts>>,
}

pub(super) struct WindowInput {
    operator: WindowOperator,
    decoder: Option<crate::histogram_stats::StatisticsDecoder>,
}

struct PendingValue {
    value: Option<(i64, ValueParts)>,
}

pub(super) struct WindowMemberState<'a> {
    pending: PendingValue,
    first_label: Option<&'a [u8]>,
}

pub(super) enum Contribution {
    Missing,
    Added(Option<AnnotationKind>),
}

pub(super) trait MemberInput: Sized {
    type Config: Copy;
    type State<'a>;

    fn open<'a>(
        config: Self::Config,
        plan: &Plan,
        series: &'a impl Series,
        account: &QueryAccounting,
    ) -> (Self, Self::State<'a>);
    fn reader_bounds(series: &impl Series, bounds: TimeBounds, width: i64) -> TimeBounds;
    fn advance<S: SeriesSource>(
        plan: &Plan,
        ordinal: usize,
        member: &mut Member<'_, Self>,
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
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
        row: &mut Row,
    ) -> Result<Contribution, StorageError>;
}

enum MetricName<'a> {
    Borrowed(&'a [u8]),
    Owned(AccountedVec<u8>),
}

/// One group binding and its diagnostic name; computed names own stable storage.
pub(super) struct Membership<'a> {
    group: usize,
    name: MetricName<'a>,
}

impl Membership<'_> {
    fn name(&self) -> &[u8] {
        match &self.name {
            MetricName::Borrowed(name) => name,
            MetricName::Owned(name) => name,
        }
    }
}

pub(super) struct Member<'a, I: MemberInput> {
    through: Option<i64>,
    input: I,
    state: I::State<'a>,
    logical: u64,
}

impl MemberInput for WindowInput {
    type Config = WindowOperator;
    type State<'a> = WindowMemberState<'a>;

    fn open<'a>(
        config: Self::Config,
        plan: &Plan,
        series: &'a impl Series,
        _account: &QueryAccounting,
    ) -> (Self, Self::State<'a>) {
        (
            Self {
                operator: config,
                decoder: plan
                    .statistics_only
                    .then(crate::histogram_stats::StatisticsDecoder::default),
            },
            WindowMemberState {
                pending: PendingValue { value: None },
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
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        plan.advance_window_member(
            ordinal,
            member,
            name,
            reader,
            time,
            discard_pending,
            row,
            run,
        )
    }
    fn contribute(
        member: &mut Member<'_, Self>,
        time: i64,
        operator: TokenKind,
        group: &mut Group<'_>,
        drop_name: bool,
        row: &mut Row,
    ) -> Result<Contribution, StorageError> {
        let Some(value) = member.state.pending.take(time) else {
            return Ok(Contribution::Missing);
        };
        Ok(Contribution::Added(group.add_with(
            operator,
            &value.value,
            drop_name,
            crate::histogram_work::HistogramWork::streaming(row),
        )?))
    }
}

impl MemberInput for RawSelector {
    type Config = ();
    type State<'a> = ();

    fn open<'a>(
        _config: Self::Config,
        _plan: &Plan,
        series: &'a impl Series,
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
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        plan.advance_raw_member(
            ordinal,
            member,
            name,
            reader,
            time,
            discard_pending,
            row,
            run,
        )
    }
    fn contribute(
        member: &mut Member<'_, Self>,
        _time: i64,
        operator: TokenKind,
        group: &mut Group<'_>,
        drop_name: bool,
        row: &mut Row,
    ) -> Result<Contribution, StorageError> {
        let Some(point) = member.input.seed.as_ref().and_then(ProjectedSeed::selected) else {
            return Ok(Contribution::Missing);
        };
        let (_, _, value) = point.parts();
        Ok(Contribution::Added(group.add_with(
            operator,
            value,
            drop_name,
            crate::histogram_work::HistogramWork::streaming(row),
        )?))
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

    pub(super) fn restore_mapped(&mut self, point: crate::instant_select::ResumePoint<ValueParts>) {
        self.input
            .seed
            .as_mut()
            .expect("selector resume state")
            .restore_selected(point);
    }
}

impl PendingValue {
    fn put(&mut self, time: i64, value: ValueParts) {
        debug_assert!(self.value.is_none());
        self.value = Some((time, value));
    }

    fn take(&mut self, time: i64) -> Option<ValueParts> {
        let (at, _) = self.value.as_ref()?;
        debug_assert!(*at >= time);
        if *at != time {
            return None;
        }
        self.value.take().map(|(_, value)| value)
    }
}

fn finish_groups<'a>(
    descriptors: &'a [GroupDescriptor],
    groups: &mut [Group<'a>],
    operator: TokenKind,
    root: NodeId,
    time: i64,
    run: &mut FoldRun<'_>,
    mut publish: impl FnMut(
        usize,
        Option<crate::evaluator::EvaluatedSample<'a>>,
    ) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    for (i, group) in groups.iter_mut().enumerate() {
        if !group.seen {
            publish(i, None)?;
            continue;
        }
        let done = std::mem::replace(group, Group::new(&descriptors[i], i));
        let (sample, annotation) = done.finish(operator, time, run.control, run.account)?;
        if matches!(run.plan.operator, Operator::Raw)
            && let Some(kind) = annotation
        {
            run.group_annotation(root, kind, b"")?;
        }
        publish(i, sample)?;
    }
    Ok(())
}

struct Reduction<'a> {
    outer: Option<subquery::Consumer<'a>>,
    descriptors: &'a [GroupDescriptor],
    membership: &'a [Membership<'a>],
    groups: AccountedVec<Group<'a>>,
    operator: TokenKind,
    root: NodeId,
    next_tick: Option<i64>,
    waiting: usize,
}

impl<'a> Reduction<'a> {
    fn ready<I: MemberInput, S: OutputSink>(
        &mut self,
        members: &mut [Member<'_, I>],
        row: &mut Row,
        run: &mut FoldRun<'_>,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        let (control, account) = (run.control, run.account);
        self.ready_with(members, row, run, sink, |sink, i, sample| {
            let labels = sample.labels.as_ref().views_checked(account, control)?;
            scheduled_output::emit_point(
                sink,
                i,
                &labels,
                SampleRef {
                    time_ms: sample.source_time_ms,
                    start_time_ms: 0,
                    value: sample.value.as_ref(),
                },
                control,
                account,
            )?;
            account.output(1);
            Ok(())
        })
    }

    fn ready_with<I: MemberInput, S: OutputSink>(
        &mut self,
        members: &mut [Member<'_, I>],
        row: &mut Row,
        run: &mut FoldRun<'_>,
        sink: &mut S,
        mut publish: impl FnMut(
            &mut S,
            usize,
            crate::evaluator::EvaluatedSample<'a>,
        ) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        while let Some(time) = self.next_tick {
            while let Some(member) = members.get(self.waiting) {
                if member.through.is_none_or(|t| t < time) {
                    return Ok(());
                }
                self.waiting += 1;
            }
            // Storage can return pages in extent order. Floating addition uses provider roster order.
            for (ordinal, member) in members.iter_mut().enumerate() {
                let drop_name = run.plan.projection != LabelProjection::All;
                let contribution = I::contribute(
                    member,
                    time,
                    self.operator,
                    &mut self.groups[self.membership[ordinal].group],
                    drop_name,
                    row,
                )?;
                let Contribution::Added(annotation) = contribution else {
                    continue;
                };
                if matches!(run.plan.operator, Operator::Raw)
                    && let Some(kind) = annotation
                {
                    run.group_annotation(self.root, kind, self.membership[ordinal].name())?;
                }
            }
            if let Some(outer) = &mut self.outer {
                outer.finish_before(time, row, sink)?;
            }
            let outer = &mut self.outer;
            finish_groups(
                self.descriptors,
                &mut self.groups,
                self.operator,
                self.root,
                time,
                run,
                |i, sample| {
                    if let Some(outer) = outer {
                        let value = sample.map(|sample| {
                            let OwnedValue::Float(value) = sample.value else {
                                unreachable!("float group")
                            };
                            value
                        });
                        outer.receive(i, time, value, row)
                    } else if let Some(sample) = sample {
                        publish(sink, i, sample)
                    } else {
                        Ok(())
                    }
                },
            )?;
            if let Some(outer) = &mut self.outer {
                outer.finish_before(time + 1, row, sink)?;
            }
            self.waiting = 0;
            self.next_tick = time
                .checked_add(run.plan.schedule.step_ms)
                .filter(|t| *t <= run.plan.last);
        }
        Ok(())
    }
}

type RawReader<'r, 'q, Q> =
    SeriesReader<CursorSource<<crate::query_catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>>;

fn selector_collisions<'r, 'q, Q: QueryProvider + 'q>(
    roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
    run: &mut FoldRun<'_>,
) -> Result<super::graph::CollisionState, ExecutionError> {
    super::graph::CollisionState::new(
        roster.len(),
        |ordinal| {
            let (_, labels) = projected_labels(
                &roster[ordinal].value,
                LabelProjection::All,
                run.control,
                run.account,
            )?;
            crate::label_hash::full_views(labels.iter().copied(), run.control, run.account)
                .map_err(Into::into)
        },
        |left, right| {
            let left = &roster[left].value;
            let right = &roster[right].value;
            if left.label_count() != right.label_count() {
                return Ok(false);
            }
            for index in 0..left.label_count() {
                run.control.check()?;
                let a = left.label(index);
                let b = right.label(index);
                if a.name != b.name || a.value != b.value {
                    return Ok(false);
                }
            }
            Ok(true)
        },
        run.control,
        run.account,
    )
}

pub(super) struct SelectorState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    members: AccountedVec<Member<'r, RawSelector>>,
    readers: AccountedVec<RawReader<'r, 'q, Q>>,
    collisions: super::graph::CollisionState,
    check_collisions: bool,
    pub(super) output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> SelectorState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        members: AccountedVec<Member<'r, RawSelector>>,
        check_collisions: bool,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let readers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let collisions = selector_collisions::<Q>(roster, run)?;
        Ok(Self {
            members,
            readers,
            collisions,
            check_collisions,
            output: None,
        })
    }

    pub(super) fn open_readers(
        &mut self,
        plan: &Plan,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        bounds: TimeBounds,
        account: &'r QueryAccounting,
        membership: &[Membership<'_>],
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let bounds = RawSelector::reader_bounds(&row.value, bounds, plan.schedule.width);
            match crate::streaming::open_cursor(&row.value, bounds, run.control, account) {
                Ok(reader) => self.readers.push(reader),
                Err(error) => {
                    return Err(plan.arbitrate_group_failure(
                        error.into(),
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        run,
                    ));
                }
            }
        }
        Ok(())
    }

    pub(super) fn len(&self) -> usize {
        self.members.len()
    }

    pub(super) fn map_output(
        &mut self,
    ) -> (
        &mut super::graph::TickVector,
        &mut [Member<'r, RawSelector>],
    ) {
        (
            self.output.as_mut().expect("selector output"),
            &mut self.members,
        )
    }

    fn restore_output(
        output: &mut super::graph::TickVector,
        members: &mut [Member<'_, RawSelector>],
    ) {
        for sample in &mut output.samples {
            // Only a selected point carries resume state; empty and absent members restore nothing.
            let super::graph::TickValue::Selected(point) = &mut sample.value else {
                continue;
            };
            if let Some(point) = point.take() {
                members[sample.ordinal]
                    .input
                    .seed
                    .as_mut()
                    .expect("selector resume state")
                    .restore_selected(point);
            }
        }
    }

    pub(super) fn evaluate(
        &mut self,
        plan: &Plan,
        membership: &[Membership<'_>],
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<&mut super::graph::TickVector, ExecutionError> {
        let fixed = plan.fixed;
        if fixed.is_none() || self.output.is_none() {
            let evaluation_time = fixed.map_or(time, |fixed| fixed.lookup_ms);
            let mut output = if let Some(mut output) = self.output.take() {
                Self::restore_output(&mut output, &mut self.members);
                output.samples.clear();
                output
            } else {
                super::graph::TickVector::with_capacity(
                    evaluation_time,
                    self.members.len(),
                    run.account,
                )
            };
            output.time_ms = evaluation_time;
            for ordinal in 0..self.members.len() {
                if let Err(error) = plan.advance_group_member(
                    ordinal,
                    &mut self.members[ordinal],
                    membership[ordinal].name(),
                    &mut self.readers[ordinal],
                    evaluation_time,
                    false,
                    row,
                    run,
                ) {
                    Self::restore_output(&mut output, &mut self.members);
                    return Err(plan.arbitrate_group_failure(
                        error,
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        run,
                    ));
                }
            }
            for (ordinal, member) in self.members.iter_mut().enumerate() {
                if let Some(point) = member
                    .input
                    .seed
                    .as_mut()
                    .and_then(crate::instant_select::ProjectedSeed::take_selected)
                {
                    output
                        .samples
                        .push(super::graph::TickSample::selected(ordinal, point));
                }
            }
            if fixed.is_some() {
                // A fixed lookup has no later physical work; release its readers before publication.
                self.sync_resources();
                self.readers.clear();
            }
            if self.check_collisions {
                self.collisions.check(&output, run.control)?;
            }
            self.output = Some(output);
        }
        let output = self.output.as_mut().expect("evaluated selector");
        output.set_request_time(time);
        Ok(output)
    }

    pub(super) fn sync_resources(&mut self) {
        for reader in &mut *self.readers {
            reader.sync_resources();
        }
    }
}

trait SelectionValue {
    fn sample(&self) -> SampleValueRef<'_>;
}
impl SelectionValue for ValueParts {
    fn sample(&self) -> SampleValueRef<'_> {
        self.as_ref()
    }
}
impl SelectionValue for crate::instant_statistics::OwnedProjection {
    fn sample(&self) -> SampleValueRef<'_> {
        self.as_ref()
    }
}

struct ProjectedMember<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::instant_select::Projector,
{
    ordinal: usize,
    reader: Option<RawReader<'r, 'q, Q>>,
    span: SelectorSpan,
    through: Option<i64>,
    seed: Option<ProjectedSeed<P::Value>>,
    projector: P,
}

struct ProjectedState<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::instant_select::Projector,
{
    len: usize,
    members: AccountedVec<ProjectedMember<'r, 'q, Q, P>>,
    schedule: crate::streaming::selector::SelectorSchedule,
    offset_ms: i64,
    fixed: bool,
    fixed_complete: bool,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q, P> ProjectedState<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::instant_select::Projector<Error = ExecutionError> + Default,
    P::Value: SelectionValue,
{
    fn new(
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        direct: &super::graph::DirectSpec,
        plan: &Plan,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        Ok(Self {
            len: roster.len(),
            members: AccountedVec::new(run.account, MemoryKind::Workspace),
            schedule: direct.schedule,
            offset_ms: direct.offset_ms,
            fixed: plan.fixed.is_some(),
            fixed_complete: false,
            collisions: selector_collisions::<Q>(roster, run)?,
            output: Some(super::graph::TickVector::with_capacity(
                0,
                roster.len(),
                run.account,
            )),
        })
    }

    fn open_readers(
        &mut self,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        catalog: &Catalog<'q, Q>,
        run: &mut FoldRun<'r>,
    ) -> Result<(), ExecutionError> {
        let schedule = self.schedule;
        catalog.query().set_forward_range(
            schedule.start_ms,
            schedule.step_ms,
            schedule.lookback_ms.max(1),
        );
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let series = &row.value;
            let span = series.native_selector_span();
            let bounds = span.read_bounds(run.scope.data_bounds, schedule.lookback_ms);
            if bounds.start_ms > bounds.end_ms.min(schedule.end_ms) {
                continue;
            }
            let width = span.scan_width(schedule.lookback_ms).max(1);
            catalog
                .query()
                .set_forward_range(schedule.start_ms, schedule.step_ms, width);
            let reader = crate::streaming::open_cursor(series, bounds, run.control, run.account)?;
            self.members.push(ProjectedMember {
                ordinal,
                reader: Some(reader),
                span,
                through: None,
                seed: None,
                projector: P::default(),
            });
        }
        Ok(())
    }

    fn evaluate(
        &mut self,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.fixed_complete {
            self.output
                .as_mut()
                .expect("projected output")
                .set_request_time(time);
            return Ok(());
        }
        let lookup = if self.fixed {
            self.schedule.start_ms
        } else {
            time - self.offset_ms
        };
        row.work(1);
        let mut output = self.output.take().expect("projected output");
        output.samples.clear();
        for member in &mut *self.members {
            let reader = member.reader.as_mut().expect("live projected reader");
            let seed = member
                .seed
                .take()
                .map(|seed| (member.through.expect("projected selector seed"), seed));
            let window = crate::instant_select::InstantWindow::for_selector(
                lookup,
                lookup,
                self.schedule.step_ms,
                self.schedule.lookback_ms,
                member.span,
                TimeBounds {
                    start_ms: reader.bounds().start_ms,
                    end_ms: lookup,
                },
                false,
            );
            let state =
                crate::streaming::visit_once_row(reader, window, row, &mut member.projector, seed)?;
            if let Some(point) = state.selected() {
                let (source_time_ms, source_start_time_ms, value) = point.parts();
                let sample = value.sample();
                let owned = OwnedValue::from_sample_checked(
                    sample,
                    run.control,
                    run.account,
                    MemoryKind::Workspace,
                )?;
                let float_samples = crate::statistics::hold_float(run.account, sample);
                output.samples.push(super::graph::TickSample {
                    ordinal: member.ordinal,
                    value: super::graph::TickValue::Computed(ValueParts {
                        value: owned,
                        float_samples,
                    }),
                    source_time_ms,
                    source_start_time_ms,
                    drop_name: false,
                });
                run.progress.add(point.units());
            }
            member.seed = Some(state);
            member.through = Some(lookup);
        }
        if self.fixed {
            for member in &mut *self.members {
                if let Some(reader) = member.reader.as_mut() {
                    reader.sync_resources();
                }
                member.reader = None;
            }
        }
        self.collisions.check(&output, run.control)?;
        output.set_request_time(time);
        self.output = Some(output);
        self.fixed_complete = self.fixed;
        Ok(())
    }

    fn sync_resources(&mut self) {
        for member in &mut *self.members {
            if let Some(reader) = member.reader.as_mut() {
                reader.sync_resources();
            }
        }
    }
}

pub(super) enum DirectState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    Full(ProjectedState<'r, 'q, Q, crate::streaming::selector::FullValue>),
    Statistics(
        ProjectedState<'r, 'q, Q, crate::instant_statistics::ScheduledProjection<ExecutionError>>,
    ),
}

impl<'r, 'q, Q> DirectState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        direct: &super::graph::DirectSpec,
        plan: &Plan,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        if plan.statistics_only {
            Ok(Self::Statistics(ProjectedState::new(
                roster, direct, plan, run,
            )?))
        } else {
            Ok(Self::Full(ProjectedState::new(roster, direct, plan, run)?))
        }
    }

    pub(super) fn len(&self) -> usize {
        match self {
            Self::Full(state) => state.len,
            Self::Statistics(state) => state.len,
        }
    }

    pub(super) fn open_readers(
        &mut self,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        catalog: &Catalog<'q, Q>,
        run: &mut FoldRun<'r>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Full(state) => state.open_readers(roster, catalog, run),
            Self::Statistics(state) => state.open_readers(roster, catalog, run),
        }
    }

    pub(super) fn evaluate(
        &mut self,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Full(state) => state.evaluate(time, run, row),
            Self::Statistics(state) => state.evaluate(time, run, row),
        }
    }

    pub(super) fn output(&self) -> &super::graph::TickVector {
        match self {
            Self::Full(state) => state.output.as_ref().expect("direct output"),
            Self::Statistics(state) => state.output.as_ref().expect("direct output"),
        }
    }

    pub(super) fn output_mut(&mut self) -> &mut super::graph::TickVector {
        match self {
            Self::Full(state) => state.output.as_mut().expect("direct output"),
            Self::Statistics(state) => state.output.as_mut().expect("direct output"),
        }
    }

    pub(super) fn take_output(&mut self) -> super::graph::TickVector {
        match self {
            Self::Full(state) => state.output.take().expect("direct output"),
            Self::Statistics(state) => state.output.take().expect("direct output"),
        }
    }

    pub(super) fn restore_output(&mut self, output: super::graph::TickVector) {
        match self {
            Self::Full(state) => state.output = Some(output),
            Self::Statistics(state) => state.output = Some(output),
        }
    }

    pub(super) fn sync_resources(&mut self) {
        match self {
            Self::Full(state) => state.sync_resources(),
            Self::Statistics(state) => state.sync_resources(),
        }
    }
}

type DirectClock<'r, 'q, Q> = crate::streaming::selector::ClockMember<
    CursorSource<<crate::query_catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>,
>;

pub(super) struct ClockState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    len: usize,
    members: AccountedVec<(usize, SelectorSpan, Option<DirectClock<'r, 'q, Q>>)>,
    schedule: crate::streaming::selector::SelectorSchedule,
    offset_ms: i64,
    fixed: bool,
    fixed_complete: bool,
    failure: Option<ExecutionError>,
    stage_instant: bool,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> ClockState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        direct: &super::graph::DirectSpec,
        plan: &Plan,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        let collisions = selector_collisions::<Q>(roster, run)?;
        let stage_instant =
            direct.schedule.start_ms == direct.schedule.end_ms && collisions.has_collisions();
        Ok(Self {
            len: roster.len(),
            members: AccountedVec::new(run.account, MemoryKind::Workspace),
            schedule: direct.schedule,
            offset_ms: direct.offset_ms,
            fixed: plan.fixed.is_some(),
            fixed_complete: false,
            failure: None,
            stage_instant,
            collisions,
            output: Some(super::graph::TickVector::with_capacity(
                0,
                roster.len(),
                run.account,
            )),
        })
    }

    pub(super) fn open_readers(
        &mut self,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        catalog: &Catalog<'q, Q>,
        run: &mut FoldRun<'r>,
    ) -> Result<(), ExecutionError> {
        let schedule = self.schedule;
        if self.fixed || roster.len() > 1 {
            catalog.query().set_forward_range(0, 0, 0);
        }
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            run.account.work(1);
            let series = &row.value;
            let span = series.native_selector_span();
            let bounds = span.read_bounds(run.scope.data_bounds, schedule.lookback_ms);
            if bounds.start_ms > bounds.end_ms {
                continue;
            }
            if !self.fixed && roster.len() == 1 {
                let width = span.scan_width(schedule.lookback_ms).max(1);
                if bounds.end_ms > schedule.end_ms && schedule.step_ms > width {
                    catalog.query().set_forward_range(0, 0, 0);
                } else {
                    catalog
                        .query()
                        .set_forward_range(schedule.start_ms, schedule.step_ms, width);
                }
            }
            let member = crate::streaming::selector::open_clock_member(
                series,
                bounds,
                schedule,
                run.control,
                run.account,
            )?;
            self.members.push((ordinal, span, Some(member)));
        }
        Ok(())
    }

    pub(super) fn len(&self) -> usize {
        self.len
    }

    pub(super) fn evaluate(
        &mut self,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.fixed_complete {
            self.output
                .as_mut()
                .expect("clock output")
                .set_request_time(time);
            return Ok(());
        }
        let lookup = if self.fixed {
            self.schedule.start_ms
        } else {
            time - self.offset_ms
        };
        if !self.fixed {
            row.work(1);
        }
        let mut output = self.output.take().expect("clock output");
        output.samples.clear();
        if self.fixed {
            for (ordinal, span, member) in &mut *self.members {
                let member = member.take().expect("fixed clock member");
                if let Some(point) = member.fixed_point(lookup, *span, row)? {
                    let mut sample =
                        super::graph::TickSample::synthetic_float(*ordinal, 0.0, point.time_ms);
                    sample.source_start_time_ms = point.start_time_ms;
                    output.samples.push(sample);
                    run.progress.add(1);
                }
            }
        } else {
            for (ordinal, _, member) in &mut *self.members {
                let member = member.as_mut().expect("moving clock member");
                let result = member.visit(lookup, row, |_, point, units| {
                    let mut sample =
                        super::graph::TickSample::synthetic_float(*ordinal, 0.0, point.time_ms);
                    sample.source_start_time_ms = point.start_time_ms;
                    output.samples.push(sample);
                    run.progress.add(units);
                    Ok(())
                });
                if let Err(error) = result {
                    if self.stage_instant {
                        self.output = Some(output);
                        return Err(error);
                    }
                    self.failure = Some(error);
                    break;
                }
            }
        }
        if self.failure.is_none() {
            self.collisions.check(&output, run.control)?;
        }
        output.set_request_time(time);
        self.output = Some(output);
        self.fixed_complete = self.fixed;
        Ok(())
    }

    pub(super) fn take_failure(&mut self) -> Option<ExecutionError> {
        self.failure.take()
    }

    pub(super) fn output(&self) -> &super::graph::TickVector {
        self.output.as_ref().expect("clock output")
    }
    pub(super) fn output_mut(&mut self) -> &mut super::graph::TickVector {
        self.output.as_mut().expect("clock output")
    }
    pub(super) fn take_output(&mut self) -> super::graph::TickVector {
        self.output.take().expect("clock output")
    }
    pub(super) fn restore_output(&mut self, output: super::graph::TickVector) {
        self.output = Some(output);
    }
    pub(super) fn sync_resources(&mut self) {
        for (_, _, member) in &mut *self.members {
            if let Some(member) = member {
                member.sync_resources();
            }
        }
    }
}

struct SmoothMember<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    ordinal: usize,
    reader: Option<RawReader<'r, 'q, Q>>,
    decoder: Option<crate::histogram_stats::StatisticsDecoder>,
}

pub(super) struct SmoothState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
    members: AccountedVec<SmoothMember<'r, 'q, Q>>,
    schedule: crate::streaming::selector::SelectorSchedule,
    offset_ms: i64,
    lookback_ns: i64,
    scan: Option<MovingScan>,
    interval: Option<crate::streaming::MatrixInterval>,
    statistics_only: bool,
    fixed: bool,
    fixed_complete: bool,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> SmoothState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        smooth: &super::graph::SmoothSpec,
        plan: &Plan,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        Ok(Self {
            roster,
            members: AccountedVec::new(run.account, MemoryKind::Workspace),
            schedule: smooth.schedule,
            offset_ms: smooth.offset_ms,
            lookback_ns: smooth.lookback_ns,
            scan: smooth.moving.map(|(scan, _)| scan),
            interval: smooth.moving.map(|(_, interval)| interval),
            statistics_only: plan.statistics_only,
            fixed: plan.fixed.is_some(),
            fixed_complete: false,
            collisions: selector_collisions::<Q>(roster, run)?,
            output: Some(super::graph::TickVector::with_capacity(
                0,
                roster.len(),
                run.account,
            )),
        })
    }

    pub(super) fn open_readers(&mut self, run: &mut FoldRun<'r>) -> Result<(), ExecutionError> {
        let (Some(scan), Some(interval)) = (self.scan, self.interval) else {
            return Ok(());
        };
        for (ordinal, row) in self.roster.iter().enumerate() {
            run.control.check()?;
            let Some(reader) = crate::streaming::open_window_cursor(
                &row.value,
                run.scope.data_bounds,
                Some(interval),
                run.control,
                run.account,
            )?
            else {
                continue;
            };
            self.members.push(SmoothMember {
                ordinal,
                reader: Some(reader),
                decoder: scan
                    .statistics_only
                    .then(crate::histogram_stats::StatisticsDecoder::default),
            });
        }
        Ok(())
    }

    pub(super) fn len(&self) -> usize {
        self.roster.len()
    }

    fn notes(
        run: &mut FoldRun<'_>,
        kinds: &[Option<AnnotationKind>],
        name: &[u8],
    ) -> Result<(), ExecutionError> {
        for kind in kinds.iter().copied().flatten() {
            run.notes.add(
                kind,
                name,
                run.compiled.expression.arena[run.plan.argument].span,
                &run.compiled.expression.source,
                run.control,
                run.account,
            )?;
        }
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.fixed_complete {
            self.output
                .as_mut()
                .expect("smooth output")
                .set_request_time(time);
            return Ok(());
        }
        let lookup = if self.fixed {
            self.schedule.start_ms
        } else {
            time - self.offset_ms
        };
        let mut output = self.output.take().expect("smooth output");
        output.samples.clear();
        if let Some(scan) = self.scan {
            let tick = lookup + self.schedule.lookback_ms;
            let next = tick
                .checked_add(scan.schedule.step_ms)
                .filter(|next| *next <= scan.ticks.end_ms);
            for member in &mut *self.members {
                let reader = member.reader.as_mut().expect("smooth reader");
                scan.advance_tick(reader, tick, &mut member.decoder, row)?;
                let released = next.and_then(|next| {
                    reader
                        .scanned_to()
                        .map(|scanned| (next - scan.schedule.width).min(scanned))
                });
                let (mut result, _, release_from) = scan.evaluate_tick(
                    WindowOperator::SmoothedSelector,
                    reader,
                    tick,
                    released,
                    row,
                    run.control,
                    run.account,
                    &mut run.work,
                )?;
                if next.is_none() {
                    reader.close(row)?;
                }
                if result.annotations.iter().any(Option::is_some) {
                    let series = &self.roster[member.ordinal].value;
                    let name = maps::series_label(series, b"__name__", run.control, run.account)?
                        .unwrap_or_default();
                    Self::notes(run, &result.annotations, name)?;
                }
                if let Some(value) = result.value.take() {
                    output
                        .samples
                        .push(super::graph::TickSample::computed_value(
                            member.ordinal,
                            ValueParts {
                                value,
                                float_samples: result.float_samples.take(),
                            },
                            lookup,
                        ));
                }
                if let Some(released) = released
                    && reader.keep_from().is_some_and(|first| first <= released)
                {
                    reader.release(release_from.unwrap_or(released.saturating_add(1)), row)?;
                }
            }
        } else {
            let input = crate::range_extended::smooth_input(
                lookup,
                self.lookback_ns,
                Some(run.scope.data_bounds),
            );
            for (ordinal, series_row) in self.roster.iter().enumerate() {
                run.control.check()?;
                run.account.work(1);
                let result = crate::streaming::selector::smooth_once(
                    &series_row.value,
                    input,
                    self.statistics_only,
                    row,
                )?;
                if result.annotations.iter().any(Option::is_some) {
                    let name = maps::series_label(
                        &series_row.value,
                        b"__name__",
                        run.control,
                        run.account,
                    )?
                    .unwrap_or_default();
                    Self::notes(run, &result.annotations, name)?;
                }
                if let Some(value) = result.into_parts() {
                    output
                        .samples
                        .push(super::graph::TickSample::computed_value(
                            ordinal, value, lookup,
                        ));
                }
            }
        }
        self.collisions.check(&output, run.control)?;
        output.set_request_time(time);
        self.output = Some(output);
        self.fixed_complete = self.fixed;
        Ok(())
    }

    pub(super) fn output(&self) -> &super::graph::TickVector {
        self.output.as_ref().expect("smooth output")
    }
    pub(super) fn output_mut(&mut self) -> &mut super::graph::TickVector {
        self.output.as_mut().expect("smooth output")
    }
    pub(super) fn take_output(&mut self) -> super::graph::TickVector {
        self.output.take().expect("smooth output")
    }
    pub(super) fn restore_output(&mut self, output: super::graph::TickVector) {
        self.output = Some(output);
    }
    pub(super) fn sync_resources(&mut self) {
        for member in &mut *self.members {
            if let Some(reader) = member.reader.as_mut() {
                reader.sync_resources();
            }
        }
    }
}

pub(super) struct WindowState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    members: AccountedVec<Member<'r, WindowInput>>,
    readers: AccountedVec<RawReader<'r, 'q, Q>>,
    collisions: super::graph::CollisionState,
    operands: RangeOperands,
    fixed_complete: bool,
    pub(super) output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> WindowState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &[crate::query_catalog::OwnedSeries<'q, Q>],
        members: AccountedVec<Member<'r, WindowInput>>,
        spec: &super::graph::WindowSpec,
        run: &mut FoldRun<'_>,
    ) -> Result<Self, ExecutionError> {
        let plan = &spec.plan;
        let account = run.account;
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut projected = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        for row in roster {
            let (_, labels) = projected_labels(&row.value, plan.projection, run.control, account)?;
            projected.push(labels);
        }
        let collisions = super::graph::CollisionState::new(
            roster.len(),
            |ordinal| {
                crate::label_hash::full_views(
                    projected[ordinal].iter().copied(),
                    run.control,
                    account,
                )
                .map_err(Into::into)
            },
            |left, right| {
                Ok(projected[left].len() == projected[right].len()
                    && projected[left]
                        .iter()
                        .zip(projected[right].iter())
                        .all(|(a, b)| a.name == b.name && a.value == b.value))
            },
            run.control,
            account,
        )?;
        Ok(Self {
            output: Some(super::graph::TickVector::with_capacity(
                0,
                roster.len(),
                account,
            )),
            members,
            readers: AccountedVec::with_capacity_in(roster.len(), Some(&workspace)),
            collisions,
            operands: spec.operands.clone(),
            fixed_complete: false,
        })
    }

    pub(super) fn len(&self) -> usize {
        self.members.len()
    }

    pub(super) fn open_readers(
        &mut self,
        plan: &Plan,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        bounds: TimeBounds,
        account: &'r QueryAccounting,
        membership: &[Membership<'_>],
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let bounds = WindowInput::reader_bounds(&row.value, bounds, plan.schedule.width);
            match crate::streaming::open_cursor(&row.value, bounds, run.control, account) {
                Ok(reader) => self.readers.push(reader),
                Err(error) => {
                    return Err(plan.arbitrate_group_failure(
                        error.into(),
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        run,
                    ));
                }
            }
        }
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        spec: &super::graph::WindowSpec,
        membership: &[Membership<'_>],
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<&mut super::graph::TickVector, ExecutionError> {
        let plan = &spec.plan;
        if self.fixed_complete {
            let output = self.output.as_mut().expect("window output");
            output.set_computed_time(time);
            return Ok(output);
        }
        let numeric = match plan.operator {
            Operator::Numeric(window) => Some(numeric::at_time(
                window,
                time,
                &mut self.operands,
                run.control,
                run.account,
            )?),
            _ => None,
        };
        for ordinal in 0..self.members.len() {
            if let Some(window) = numeric {
                let evaluation_time = plan.fixed.map_or(time, |fixed| fixed.lookup_ms);
                let range = TimeBounds {
                    start_ms: (evaluation_time - plan.schedule.width + 1)
                        .max(self.readers[ordinal].bounds().start_ms),
                    end_ms: evaluation_time.min(self.readers[ordinal].bounds().end_ms),
                };
                if range.start_ms <= range.end_ms {
                    let grid = Grid {
                        start_ms: plan.first,
                        end_ms: evaluation_time,
                        interval_ms: plan.schedule.step_ms,
                    };
                    let (mut result, units) = numeric::ranked_window(
                        window,
                        &mut self.readers[ordinal],
                        grid,
                        range,
                        row,
                        run.control,
                        run.account,
                        &mut run.work,
                        &mut run.rank_bits,
                    )?;
                    let name = membership[ordinal].name();
                    run.annotations(&result, Some(window.parameters[0]), name)?;
                    let before = run.progress.units();
                    let produced = run.value(
                        ordinal,
                        time,
                        result.value.as_ref().map(OwnedValue::as_ref),
                        units,
                        name,
                        self.members[ordinal].state.first_label,
                        |_| Ok(Bytes::Borrowed(name)),
                    );
                    crate::statistics::add_units(
                        &mut self.members[ordinal].logical,
                        run.progress.units().saturating_sub(before),
                        run.account,
                    );
                    if let Some(value) = produced? {
                        let parts = match value {
                            SelectorValue::Owned(parts) => parts,
                            SelectorValue::Borrowed(_) if run.map_effects.is_empty() => {
                                ValueParts {
                                    value: result.value.take().expect("numeric window value"),
                                    float_samples: result.float_samples.take(),
                                }
                            }
                            SelectorValue::Borrowed(value) => {
                                let value = OwnedValue::from_sample_with(
                                    value,
                                    run.account,
                                    MemoryKind::Workspace,
                                    crate::histogram_work::HistogramWork::streaming(row),
                                )?;
                                let float_samples =
                                    crate::statistics::hold_float(run.account, value.as_ref());
                                ValueParts {
                                    value,
                                    float_samples,
                                }
                            }
                        };
                        self.members[ordinal].state.pending.put(time, parts);
                    }
                }
                self.members[ordinal].examined(
                    ordinal,
                    plan.fixed
                        .map_or(evaluation_time, |_| plan.last.max(evaluation_time)),
                    false,
                    run,
                )?;
                let next = evaluation_time.checked_add(plan.schedule.step_ms);
                if let Some(scanned) = self.readers[ordinal].scanned_to() {
                    let through =
                        next.map_or(scanned, |next| (next - plan.schedule.width).min(scanned));
                    if self.readers[ordinal]
                        .keep_from()
                        .is_some_and(|first| first <= through)
                    {
                        crate::streaming::Vector::release(
                            &mut self.readers[ordinal],
                            through.saturating_add(1),
                            row,
                        )?;
                    }
                }
            } else if let Err(error) = plan.advance_group_member(
                ordinal,
                &mut self.members[ordinal],
                membership[ordinal].name(),
                &mut self.readers[ordinal],
                time,
                false,
                row,
                run,
            ) {
                return Err(plan.arbitrate_group_failure(
                    error,
                    ordinal,
                    &mut self.members,
                    &mut self.readers,
                    membership,
                    run,
                ));
            }
        }
        if plan.fixed.is_some() && spec.repeat {
            self.sync_resources();
            self.readers.clear();
        }
        let output = self.output.as_mut().expect("window output");
        output.samples.clear();
        for (ordinal, member) in self.members.iter_mut().enumerate() {
            if let Some(value) = member.state.pending.take(time) {
                output
                    .samples
                    .push(super::graph::TickSample::computed_value(
                        ordinal, value, time,
                    ));
            }
        }
        output.set_computed_time(time);
        self.collisions.check(output, run.control)?;
        self.fixed_complete = plan.fixed.is_some() && spec.repeat;
        Ok(output)
    }

    pub(super) fn sync_resources(&mut self) {
        for reader in &mut *self.readers {
            reader.sync_resources();
        }
    }
}

pub(super) struct AggregateState<'d, 'r> {
    pub(super) descriptors: &'d [GroupDescriptor],
    membership: &'d [Membership<'r>],
    groups: AccountedVec<Group<'d>>,
    operator: TokenKind,
    root: NodeId,
    fixed: bool,
    collisions: super::graph::CollisionState,
    pub(super) output: Option<super::graph::TickVector>,
}

impl<'d, 'r> AggregateState<'d, 'r> {
    pub(super) fn new(
        root: NodeId,
        fixed: bool,
        descriptors: &'d [GroupDescriptor],
        membership: &'d [Membership<'r>],
        run: &mut FoldRun<'_>,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut groups = AccountedVec::with_capacity_in(descriptors.len(), Some(&workspace));
        for (i, descriptor) in descriptors.iter().enumerate() {
            groups.push(Group::new(descriptor, i));
        }
        let operator = match &run.compiled.expression.arena[root].expression {
            Expr::Aggregate { operator, .. } => *operator,
            _ => unreachable!("graph aggregate"),
        };
        let collisions = super::graph::CollisionState::new(
            descriptors.len(),
            |ordinal| {
                crate::label_hash::full(&descriptors[ordinal].labels, run.control, run.account)
                    .map_err(Into::into)
            },
            |left, right| Ok(descriptors[left].labels.same(&descriptors[right].labels)),
            run.control,
            run.account,
        )?;
        Ok(Self {
            descriptors,
            membership,
            groups,
            operator,
            root,
            fixed,
            collisions,
            output: None,
        })
    }

    pub(super) fn len(&self) -> usize {
        self.descriptors.len()
    }

    pub(super) fn evaluate(
        &mut self,
        input: &super::graph::TickVector,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<&mut super::graph::TickVector, ExecutionError> {
        if !self.fixed || self.output.is_none() {
            let mut output = self.output.take().unwrap_or_else(|| {
                super::graph::TickVector::with_capacity(time, self.groups.len(), run.account)
            });
            output.samples.clear();
            for sample in &input.samples {
                let member = &self.membership[sample.ordinal];
                let annotation = self.groups[member.group].add_with(
                    self.operator,
                    sample.value.owned(),
                    run.plan.projection != LabelProjection::All,
                    crate::histogram_work::HistogramWork::streaming(row),
                )?;
                if let Some(kind) = annotation {
                    run.group_annotation(self.root, kind, member.name())?;
                }
            }
            finish_groups(
                self.descriptors,
                &mut self.groups,
                self.operator,
                self.root,
                time,
                run,
                |_, sample| {
                    if let Some(sample) = sample {
                        output
                            .samples
                            .push(super::graph::TickSample::computed(sample));
                    }
                    Ok(())
                },
            )?;
            self.collisions.check(&output, run.control)?;
            self.output = Some(output);
        }
        let output = self.output.as_mut().expect("evaluated aggregate");
        output.set_computed_time(time);
        Ok(output)
    }
}

pub(super) struct ComputedAggregateState {
    pub(super) descriptors: AccountedVec<GroupDescriptor>,
    membership: AccountedVec<Membership<'static>>,
    positions: crate::position_index::PositionIndex,
    collisions: super::graph::CollisionState,
    pub(super) output: Option<super::graph::TickVector>,
    root: NodeId,
    fixed: bool,
    fixed_complete: bool,
}

impl ComputedAggregateState {
    pub(super) fn new(root: NodeId, fixed: bool, account: &QueryAccounting) -> Self {
        Self {
            descriptors: AccountedVec::new(account, MemoryKind::Workspace),
            membership: AccountedVec::new(account, MemoryKind::Workspace),
            positions: crate::position_index::PositionIndex::new(account),
            collisions: super::graph::CollisionState::empty_appendable(account),
            output: None,
            root,
            fixed,
            fixed_complete: false,
        }
    }

    pub(super) fn len(&self) -> usize {
        self.descriptors.len()
    }

    pub(super) fn rebind(
        &mut self,
        children: &[GroupDescriptor],
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        for child in children {
            Plan::append_computed_group_member(
                self.root,
                child,
                &mut self.descriptors,
                &mut self.membership,
                &mut self.positions,
                run,
            )?;
        }
        self.collisions.append(
            self.descriptors.len(),
            |ordinal| {
                crate::label_hash::full(&self.descriptors[ordinal].labels, run.control, run.account)
                    .map_err(Into::into)
            },
            |left, right| {
                Ok(self.descriptors[left]
                    .labels
                    .same(&self.descriptors[right].labels))
            },
            run.control,
            run.account,
        )?;
        self.fixed_complete = false;
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        input: &super::graph::TickVector,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.fixed && self.fixed_complete {
            self.output
                .as_mut()
                .expect("computed aggregate output")
                .set_computed_time(time);
            return Ok(());
        }
        let mut tick =
            AggregateState::new(self.root, false, &self.descriptors, &self.membership, run)?;
        tick.output = self.output.take();
        tick.collisions = std::mem::replace(
            &mut self.collisions,
            super::graph::CollisionState::empty(run.account),
        );
        let result = tick.evaluate(input, time, run, row).map(|_| ());
        self.output = tick.output.take();
        self.collisions = std::mem::replace(
            &mut tick.collisions,
            super::graph::CollisionState::empty(run.account),
        );
        result?;
        self.fixed_complete = self.fixed;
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
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let fixed = self.fixed.map(|fixed| fixed.lookup_ms);
        while member.through.is_none_or(|old| old < time) {
            let tick = if let Some(fixed) = fixed {
                fixed
            } else {
                match member.through {
                    None => self.first,
                    Some(previous) => previous
                        .checked_add(self.schedule.step_ms)
                        .filter(|tick| *tick <= time)
                        .ok_or(StorageError::Invalid("invalid raw selector drain schedule"))?,
                }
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
            let state = crate::streaming::visit_once_row(
                reader,
                window,
                row,
                &mut crate::streaming::selector::FullValue,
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
                    name,
                    None,
                    |_| Ok(Bytes::Borrowed(name)),
                )?;
            } else {
                run.value(ordinal, tick, None, 0, name, None, |_| {
                    Ok(Bytes::Borrowed(name))
                })?;
            }
            crate::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            member.restore_raw(state);
            // Fixed input has one lookup; its watermark also completes the failure-only drain.
            member.examined(
                ordinal,
                fixed.map_or(tick, |_| self.last.max(tick)),
                discard_pending,
                run,
            )?;
        }
        Ok(())
    }

    fn advance_group_member<I: MemberInput, S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_, I>,
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        I::advance(
            self,
            ordinal,
            member,
            name,
            reader,
            time,
            discard_pending,
            row,
            run,
        )
    }

    fn advance_window_member<S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_, WindowInput>,
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let scan = self.series_scan();
        let fixed = self.fixed.map(|fixed| fixed.lookup_ms);
        while member.through.is_none_or(|t| t < time) {
            let tick = if let Some(fixed) = fixed {
                fixed
            } else {
                match member.through {
                    None => self.first,
                    Some(previous) => previous
                        .checked_add(self.schedule.step_ms)
                        .filter(|tick| *tick <= time)
                        .ok_or(StorageError::Invalid("invalid group window schedule"))?,
                }
            };
            scan.advance_tick(reader, tick, &mut member.input.decoder, row)?;
            let next = tick.checked_add(self.schedule.step_ms);
            let released = next.and_then(|next| {
                reader
                    .scanned_to()
                    .map(|scanned| (next - self.schedule.width).min(scanned))
            });
            let (mut result, units, release_from) = scan.evaluate_tick(
                member.input.operator,
                reader,
                tick,
                released,
                row,
                run.control,
                run.account,
                &mut run.work,
            )?;
            run.window_notes(&result.annotations, name)?;
            let before = run.progress.units();
            let produced = run.value(
                ordinal,
                tick,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                name,
                member.state.first_label,
                |_| Ok(Bytes::Borrowed(name)),
            );
            crate::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            if let Some(value) = produced?
                && !discard_pending
            {
                let value = match value {
                    crate::streaming::selector::SelectorValue::Owned(parts) => parts,
                    crate::streaming::selector::SelectorValue::Borrowed(_)
                        if run.map_effects.is_empty() =>
                    {
                        ValueParts {
                            value: result.value.take().expect("pending window value"),
                            float_samples: result.float_samples.take(),
                        }
                    }
                    crate::streaming::selector::SelectorValue::Borrowed(value) => {
                        let value = OwnedValue::from_sample_with(
                            value,
                            run.account,
                            MemoryKind::Workspace,
                            crate::histogram_work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::statistics::hold_float(run.account, value.as_ref());
                        ValueParts {
                            value,
                            float_samples,
                        }
                    }
                };
                member
                    .state
                    .pending
                    .put(fixed.map_or(tick, |_| time), value);
            }
            member.examined(
                ordinal,
                fixed.map_or(tick, |_| self.last.max(tick)),
                discard_pending,
                run,
            )?;
            if let Some(released) = released
                && reader.keep_from().is_some_and(|first| first <= released)
            {
                reader.release(release_from.unwrap_or(released.saturating_add(1)), row)?;
            }
        }
        Ok(())
    }

    fn arbitrate_group_failure<I: MemberInput, S: SeriesSource>(
        &self,
        mut error: ExecutionError,
        ordinal: usize,
        members: &mut [Member<'_, I>],
        readers: &mut [SeriesReader<S>],
        membership: &[Membership<'_>],
        run: &mut FoldRun<'_>,
    ) -> ExecutionError {
        if group_error_bypasses_arbiter(&error) {
            return error;
        }
        let mut winner = ordinal;
        for earlier in 0..ordinal {
            let mut failure = None;
            while members[earlier].through.is_none_or(|time| time < self.last) {
                let tick = match members[earlier].through {
                    None => Ok(self.first),
                    Some(previous) => previous
                        .checked_add(self.schedule.step_ms)
                        .filter(|tick| *tick <= self.last)
                        .ok_or(StorageError::Invalid("invalid group drain schedule")),
                };
                let tick = match tick {
                    Ok(tick) => tick,
                    Err(error) => {
                        failure = Some(error.into());
                        break;
                    }
                };
                let mut drain_row = Row::new(run.control, run.account);
                let result = drain_row.begin().and_then(|()| {
                    self.advance_group_member(
                        earlier,
                        &mut members[earlier],
                        membership[earlier].name(),
                        &mut readers[earlier],
                        tick,
                        true,
                        &mut drain_row,
                        run,
                    )
                });
                readers[earlier].sync_resources();
                drain_row.end();
                if let Err(earlier_error) = result {
                    failure = Some(earlier_error);
                    break;
                }
            }
            if let Some(earlier_error) = failure {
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
            if let Some(fixed) = self.fixed {
                logical = crate::statistics::repeated_units(logical, fixed.copies, run.account);
            }
            run.progress.fail(logical);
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
            Operator::Raw => unreachable!("raw aggregates execute through Graph"),
            Operator::Single(_) | Operator::Numeric(_) => {
                unreachable!("stored or numeric window is not grouped")
            }
        }
    }

    fn append_computed_group_member(
        root: NodeId,
        child: &GroupDescriptor,
        descriptors: &mut AccountedVec<GroupDescriptor>,
        membership: &mut AccountedVec<Membership<'static>>,
        positions: &mut crate::position_index::PositionIndex,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let Expr::Aggregate {
            grouping, without, ..
        } = &run.compiled.expression.arena[root].expression
        else {
            unreachable!("computed aggregate")
        };
        run.control.check()?;
        let hash = crate::evaluator_roster::group_hash(
            &child.labels,
            grouping.as_deref(),
            *without,
            run.control,
            run.account,
        )?;
        let mut labels = crate::evaluator_roster::copy_group_key(
            &child.labels,
            grouping.as_deref(),
            *without,
            run.control,
            run.account,
        )?;
        labels.reset_checked(run.account, run.control)?;
        let group = positions.find(
            hash,
            |position| Ok(descriptors[position].labels.same(&labels)),
            run.control,
            run.account,
        )?;
        let group = if let Some(group) = group {
            group
        } else {
            let group = descriptors.len();
            descriptors.push(GroupDescriptor {
                hash,
                labels,
                whole_drop_name: None,
            });
            positions.insert_new(
                hash,
                group,
                |position| Ok(descriptors[position].hash),
                run.control,
                run.account,
            )?;
            group
        };
        let name = child
            .labels
            .get_checked(b"__name__", run.account, run.control)?;
        let mut owned = AccountedVec::new(run.account, MemoryKind::Workspace);
        crate::result::append_bytes_checked(&mut owned, name, run.account, run.control)?;
        membership.push(Membership {
            group,
            name: MetricName::Owned(owned),
        });
        Ok(())
    }

    pub(super) fn prepare_computed_group_members(
        &self,
        root: NodeId,
        children: &[GroupDescriptor],
        run: &mut FoldRun<'_>,
    ) -> Result<
        (
            AccountedVec<GroupDescriptor>,
            AccountedVec<Membership<'static>>,
        ),
        ExecutionError,
    > {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut descriptors =
            AccountedVec::<GroupDescriptor>::new(run.account, MemoryKind::Workspace);
        let mut membership = AccountedVec::with_capacity_in(children.len(), Some(&workspace));
        let mut positions = crate::position_index::PositionIndex::new(run.account);
        for child in children {
            Self::append_computed_group_member(
                root,
                child,
                &mut descriptors,
                &mut membership,
                &mut positions,
                run,
            )?;
        }
        Ok((descriptors, membership))
    }

    pub(super) fn prepare_selector_members<'a, 'q, Q: QueryProvider + 'q>(
        &self,
        roster: &'a [crate::query_catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
    ) -> Result<
        (
            AccountedVec<Member<'a, RawSelector>>,
            AccountedVec<Membership<'a>>,
        ),
        ExecutionError,
    > {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut members = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let mut membership = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let series = &row.value;
            let (name, _) = projected_labels(series, self.projection, run.control, run.account)?;
            let (input, state) = RawSelector::open((), self, series, run.account);
            members.push(Member {
                through: None,
                input,
                state,
                logical: 0,
            });
            membership.push(Membership {
                group: ordinal,
                name: MetricName::Borrowed(name),
            });
        }
        Ok((members, membership))
    }

    pub(super) fn prepare_window_members<'a, 'q, Q: QueryProvider + 'q>(
        &self,
        roster: &'a [crate::query_catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        operator: WindowOperator,
    ) -> Result<
        (
            AccountedVec<Member<'a, WindowInput>>,
            AccountedVec<Membership<'a>>,
        ),
        ExecutionError,
    > {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut members = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let mut membership = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let series = &row.value;
            let (name, _) = projected_labels(series, self.projection, run.control, run.account)?;
            let (input, state) = WindowInput::open(operator, self, series, run.account);
            members.push(Member {
                through: None,
                input,
                state,
                logical: 0,
            });
            membership.push(Membership {
                group: ordinal,
                name: MetricName::Borrowed(name),
            });
        }
        Ok((members, membership))
    }

    pub(super) fn prepare_group_members<'a, 'q, I: MemberInput, Q: QueryProvider + 'q>(
        &self,
        root: NodeId,
        roster: &'a [crate::query_catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        config: I::Config,
    ) -> Result<
        (
            AccountedVec<GroupDescriptor>,
            AccountedVec<Member<'a, I>>,
            AccountedVec<Membership<'a>>,
        ),
        ExecutionError,
    > {
        let (control, account) = (run.control, run.account);
        let Expr::Aggregate {
            grouping, without, ..
        } = &run.compiled.expression.arena[root].expression
        else {
            unreachable!()
        };
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut members = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let mut membership = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let mut descriptors = AccountedVec::<GroupDescriptor>::new(account, MemoryKind::Workspace);
        let mut positions = crate::position_index::PositionIndex::new(account);
        let mut projected = AccountedVec::<LabelRef<'_>>::new(account, MemoryKind::Workspace);
        for row in roster {
            control.check()?;
            let series = &row.value;
            let (name, labels) = projected_labels(series, self.projection, control, account)?;
            let hash = group_hash_refs(&labels, grouping.as_deref(), *without, control, account)?;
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
            let same_labels = |group: &GroupDescriptor| {
                group.labels.0.len() == projected.len()
                    && group
                        .labels
                        .0
                        .iter()
                        .zip(projected.iter())
                        .all(|(a, b)| &*a.name == b.name && &*a.value == b.value)
            };
            let group = if let Some(group) = positions.find(
                hash,
                |position| Ok(same_labels(&descriptors[position])),
                control,
                account,
            )? {
                group
            } else {
                let group = descriptors.len();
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
                positions.insert_new(
                    hash,
                    group,
                    |position| Ok(descriptors[position].hash),
                    control,
                    account,
                )?;
                group
            };
            let (input, state) = I::open(config, self, series, account);
            members.push(Member {
                through: None,
                input,
                state,
                logical: 0,
            });
            membership.push(Membership {
                group,
                name: MetricName::Borrowed(name),
            });
        }
        Ok((descriptors, members, membership))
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
        let Expr::Aggregate { operator, .. } = &run.compiled.expression.arena[root].expression
        else {
            unreachable!()
        };
        catalog.with_roster(self.selector, |roster| {
            if roster.is_empty() {
                return Ok(());
            }
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let (descriptors, mut members, membership) =
                self.prepare_group_members::<I, Q>(root, roster, run, config)?;
            let mut groups = AccountedVec::with_capacity_in(descriptors.len(), Some(&workspace));
            for (i, d) in descriptors.iter().enumerate() {
                groups.push(Group::new(d, i));
            }
            let outer = self
                .outer
                .map(|spec| {
                    spec.open(
                        TimeBounds {
                            start_ms: self.first,
                            end_ms: self.last,
                        },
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
                membership: &membership,
                groups,
                operator: *operator,
                root,
                next_tick: Some(self.first),
                waiting: 0,
            };
            let result: Result<(), ExecutionError> = (|| {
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
                                &membership,
                                run,
                            ));
                        }
                    }
                }
                while let Some(time) = reduction.next_tick {
                    let mut row = Row::new(control, account);
                    row.begin()?;
                    let tick_result: Result<(), ExecutionError> = (|| {
                        for ordinal in 0..members.len() {
                            if let Err(error) = self.advance_group_member(
                                ordinal,
                                &mut members[ordinal],
                                membership[ordinal].name(),
                                &mut readers[ordinal],
                                time,
                                false,
                                &mut row,
                                run,
                            ) {
                                return Err(self.arbitrate_group_failure(
                                    error,
                                    ordinal,
                                    &mut members,
                                    &mut readers,
                                    &membership,
                                    run,
                                ));
                            }
                        }
                        reduction.ready(&mut members, &mut row, run, sink)?;
                        Ok(())
                    })();
                    for reader in &mut *readers {
                        reader.sync_resources();
                    }
                    if let Some(outer) = &mut reduction.outer {
                        outer.sync_resources();
                    }
                    row.end();
                    tick_result?;
                }
                Ok(())
            })();
            catalog.query().forward_range_work(
                run.work.folds,
                run.work.max_windows,
                run.work.max_resets,
            );
            result?;
            if let Some(outer) = &mut reduction.outer {
                let last = self.outer.expect("computed group consumer").last;
                let mut final_row = Row::new(control, account);
                outer.finish_before(last + 1, &mut final_row, sink)?;
                outer.sync_resources();
                catalog.query().forward_range_work(
                    outer.work.folds,
                    outer.work.max_windows,
                    outer.work.max_resets,
                );
            }
            Ok(())
        })
    }
}

#[cfg(test)]
mod layout_tests {
    use super::*;

    #[test]
    #[cfg(target_pointer_width = "64")]
    fn window_members_have_one_pending_slot_and_no_open_window_storage() {
        assert_eq!(
            std::mem::size_of::<<RawSelector as MemberInput>::State<'static>>(),
            0
        );
        assert!(std::mem::size_of::<WindowInput>() < 176);
        assert_eq!(
            std::mem::size_of::<PendingValue>(),
            std::mem::size_of::<Option<(i64, ValueParts)>>()
        );
        assert!(std::mem::size_of::<WindowMemberState<'static>>() < 88);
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
        assert_eq!(std::mem::size_of::<Member<'static, RawSelector>>(), 104);
        assert!(std::mem::size_of::<Member<'static, WindowInput>>() < 320);
    }
}
