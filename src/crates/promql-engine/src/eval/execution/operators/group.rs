// SPDX-License-Identifier: GPL-3.0-or-later
//! A group becomes ready when each member has examined its tick, including empty input.
use super::*;
use crate::{
    base::statistics::ValueParts,
    eval::instant_select::ProjectedSeed,
    eval::series::{CursorSource, Row, SeriesReader, SeriesSource, Vector},
    functions::aggregate::aggregation::Group,
    model::result::{OwnedLabels, OwnedValue},
    plan::descriptors::{GroupDescriptor, group_hash_refs},
    storage::{LabelRef, SelectorSpan},
};
use std::num::NonZeroU32;

pub(super) struct RawSelector<T = ValueParts> {
    widest_ms: i64,
    seed: Option<ProjectedSeed<T>>,
}

/// The selector owns election, credits and source order for both consumers.
pub(super) trait RawSelection: Sized {
    fn lookup<S: SeriesSource>(
        ordinal: usize,
        reader: &mut SeriesReader<S>,
        window: crate::eval::instant_select::InstantWindow,
        seed: Option<(i64, ProjectedSeed<Self>)>,
        exact: Option<&mut dyn FnMut(SampleValueRef<'_>)>,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<ProjectedSeed<Self>, ExecutionError>;

    fn credit(
        ordinal: usize,
        time: i64,
        name: &[u8],
        state: &ProjectedSeed<Self>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError>;
}

impl RawSelection for ValueParts {
    fn lookup<S: SeriesSource>(
        ordinal: usize,
        reader: &mut SeriesReader<S>,
        window: crate::eval::instant_select::InstantWindow,
        seed: Option<(i64, ProjectedSeed<Self>)>,
        _: Option<&mut dyn FnMut(SampleValueRef<'_>)>,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<ProjectedSeed<Self>, ExecutionError> {
        if let Some(headers) = &mut run.raw_headers {
            crate::eval::series::visit_once_row(reader, window, row, &mut headers[ordinal], seed)
        } else {
            crate::eval::series::visit_once_row(
                reader,
                window,
                row,
                &mut crate::eval::series::selector::FullValue,
                seed,
            )
        }
    }

    fn credit(
        ordinal: usize,
        time: i64,
        name: &[u8],
        state: &ProjectedSeed<Self>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let point = state.selected();
        run.value(
            ordinal,
            time,
            point.map(|point| point.parts().2.as_ref()),
            point.map_or(0, |point| point.units()),
            name,
            None,
            |_| Ok(Bytes::Borrowed(name)),
        )?;
        Ok(())
    }
}

/// A histogram belongs to the provider until the aggregate consumes it on this cursor.
pub(super) enum FoldSeed {
    Float(f64, crate::base::statistics::OwnedSamples),
    Histogram,
}

struct FoldProjection;

impl crate::eval::instant_select::Projector for FoldProjection {
    const ACCESS_UNSELECTED: bool = false;
    type Value = FoldSeed;
    type Error = ExecutionError;

    fn project(
        &mut self,
        value: SampleValueRef<'_>,
        _: &Control,
        account: &QueryAccounting,
    ) -> Result<FoldSeed, ExecutionError> {
        Ok(match value {
            SampleValueRef::Float(value) => FoldSeed::Float(
                value,
                crate::base::statistics::OwnedSamples::new(account, 1),
            ),
            _ => FoldSeed::Histogram,
        })
    }
}

impl RawSelection for FoldSeed {
    fn lookup<S: SeriesSource>(
        _: usize,
        reader: &mut SeriesReader<S>,
        window: crate::eval::instant_select::InstantWindow,
        seed: Option<(i64, ProjectedSeed<Self>)>,
        exact: Option<&mut dyn FnMut(SampleValueRef<'_>)>,
        row: &mut Row,
        _: &mut FoldRun<'_>,
    ) -> Result<ProjectedSeed<Self>, ExecutionError> {
        let previous = seed
            .as_ref()
            .and_then(|(_, seed)| seed.selected())
            .and_then(|point| {
                let (time, _, value) = point.parts();
                matches!(value, Self::Histogram).then_some(time)
            });
        let result = crate::eval::series::visit_retained_histogram_row(
            reader,
            window,
            row,
            &mut FoldProjection,
            seed,
            previous,
            exact,
        )?;
        if result.selected().is_none()
            && let Some(through) = reader.scanned_to()
        {
            reader.release(through.saturating_add(1), row)?;
        }
        Ok(result)
    }

    fn credit(
        _: usize,
        time: i64,
        _: &[u8],
        state: &ProjectedSeed<Self>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let point = state.selected();
        run.credit_input(
            time,
            point.map_or(0, |point| point.units()),
            point.is_some(),
            None,
        )
    }
}

pub(super) struct WindowInput {
    operator: WindowOperator,
    state: WindowInputState,
    /// The size of a sample that opening the reader consumed, until a tick credits it. Its time is
    /// the start of the reader's bounds. Small enough for the padding after `operator`.
    primed: Option<NonZeroU32>,
}

enum WindowInputState {
    Read(Option<crate::histogram::stats::StatisticsDecoder>),
    Instant(Option<AccountedBox<window::InstantTail>>),
    Rate(window::rate::MovingRate),
    Fold(window::fold::MovingFold),
    HeaderWindow(AccountedBox<window::fold::HeaderWindow>),
    Special(AccountedBox<window::special::MovingSpecial>),
    Anchored(AccountedBox<window::transitions::AnchoredTransitions>),
    Transition(Option<AccountedBox<window::transitions::Transitions>>),
    Regression(Option<AccountedBox<numeric::MovingRegression>>),
    Endpoint(window::endpoint::MovingEndpoint),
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
        publish_time: i64,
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
}

pub(super) struct Membership<N> {
    group: usize,
    name: N,
}

pub(super) enum Memberships<'a> {
    Borrowed(AccountedVec<Membership<&'a [u8]>>),
    Owned(AccountedVec<Membership<AccountedVec<u8>>>),
}

impl Memberships<'_> {
    fn at(&self, ordinal: usize) -> Membership<&[u8]> {
        match self {
            Self::Borrowed(rows) => Membership {
                group: rows[ordinal].group,
                name: rows[ordinal].name,
            },
            Self::Owned(rows) => Membership {
                group: rows[ordinal].group,
                name: &rows[ordinal].name,
            },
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
    type State<'a> = Option<&'a [u8]>;

    fn open<'a>(
        config: Self::Config,
        plan: &Plan,
        series: &'a impl Series,
        account: &QueryAccounting,
    ) -> (Self, Self::State<'a>) {
        let moving = plan.fixed.is_none() && !plan.statistics_only && plan.schedule.width > 0;
        let overlap = moving && plan.schedule.step_ms < plan.schedule.width;
        let read = || {
            WindowInputState::Read(
                plan.statistics_only
                    .then(crate::histogram::stats::StatisticsDecoder::default),
            )
        };
        let state = if let Operator::Numeric(window) = plan.operator {
            if overlap
                && matches!(
                    window.kind,
                    NumericRangeFunction::Deriv | NumericRangeFunction::PredictLinear
                )
            {
                WindowInputState::Regression(None)
            } else {
                read()
            }
        } else if let WindowOperator::Rolling(RollingOperator::Extrapolated {
            start_timestamps,
            ..
        }) = config
            && moving
        {
            WindowInputState::Rate(window::rate::MovingRate::new(start_timestamps))
        } else if moving && matches!(config, WindowOperator::Transitions { anchored: true, .. }) {
            WindowInputState::Anchored(AccountedBox::new(
                window::transitions::AnchoredTransitions::default(),
                &AllocationContext::new(account, MemoryKind::Workspace),
            ))
        } else if plan.fixed.is_none()
            && plan.schedule.width > 0
            && matches!(
                config,
                WindowOperator::Rolling(RollingOperator::Extended { .. })
            )
            && (!plan.statistics_only
                || window::special::MovingSpecial::disjoint(&plan.series_scan()))
        {
            WindowInputState::Special(AccountedBox::new(
                window::special::MovingSpecial::new(&plan.series_scan()),
                &AllocationContext::new(account, MemoryKind::Workspace),
            ))
        } else if matches!(config, WindowOperator::Instant { .. }) && overlap {
            WindowInputState::Instant(None)
        } else if plan.statistics_only
            && plan.fixed.is_none()
            && plan.schedule.width > 0
            && let Some(window) = window::fold::HeaderWindow::new(config)
        {
            WindowInputState::HeaderWindow(AccountedBox::new(
                window,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ))
        } else if overlap && let Some(fold) = window::fold::MovingFold::new(config) {
            WindowInputState::Fold(fold)
        } else if overlap
            && matches!(
                config,
                WindowOperator::Transitions {
                    anchored: false,
                    ..
                }
            )
        {
            WindowInputState::Transition(None)
        } else if overlap && config == WindowOperator::Select(FoldKind::First) {
            WindowInputState::Endpoint(window::endpoint::MovingEndpoint::First(None))
        } else if overlap && config == WindowOperator::Last {
            WindowInputState::Endpoint(window::endpoint::MovingEndpoint::Last(None))
        } else {
            read()
        };
        (
            Self {
                operator: config,
                state,
                primed: None,
            },
            (series.label_count() > 0).then(|| series.label(0).name),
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
        publish_time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        // The generic driver only revisits window members for fault arbitration.
        debug_assert!(discard_pending);
        plan.advance_window_member(
            ordinal,
            member,
            name,
            reader,
            time,
            publish_time,
            discard_pending,
            row,
            run,
        )
        .map(drop)
    }
}

impl<T: RawSelection> MemberInput for RawSelector<T> {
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
        publish_time: i64,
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
            publish_time,
            discard_pending,
            None,
            row,
            run,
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

impl<T: RawSelection> Member<'_, RawSelector<T>> {
    fn restore_raw(&mut self, state: ProjectedSeed<T>) {
        debug_assert!(self.input.seed.is_none());
        self.input.seed = Some(state);
    }
}

impl Member<'_, RawSelector> {
    pub(super) fn restore_mapped(
        &mut self,
        point: crate::eval::instant_select::ResumePoint<ValueParts>,
    ) {
        self.input
            .seed
            .as_mut()
            .expect("selector resume state")
            .restore_selected(point);
    }
}

type RawReader<'r, 'q, Q> =
    SeriesReader<CursorSource<<crate::plan::catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>>;

fn selector_collisions<'r, 'q, Q: QueryProvider + 'q>(
    roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            crate::model::label_hash::full_views(labels.iter().copied(), run.control, run.account)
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

pub(super) fn projected_collisions<Q: QueryProvider>(
    roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
    plan: &Plan,
    run: &mut FoldRun<'_>,
) -> Result<super::graph::CollisionState, ExecutionError> {
    let account = run.account;
    // With delayed removal an intermediate range function leaves duplicate checks to its consumer.
    if plan.reports_absence(run.compiled)
        || plan.delays_window_group_labels(run.compiled.options.delayed_name_removal)
    {
        return Ok(super::graph::CollisionState::empty(account));
    }
    collisions_at::<Q>(roster, plan.projection, run.control, account)
}

fn collisions_at<Q: QueryProvider>(
    roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
    projection: LabelProjection,
    control: &Control,
    account: &QueryAccounting,
) -> Result<super::graph::CollisionState, ExecutionError> {
    let workspace = AllocationContext::new(account, MemoryKind::Workspace);
    let mut projected = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
    for row in roster {
        let (_, labels) = projected_labels(&row.value, projection, control, account)?;
        projected.push(labels);
    }
    super::graph::CollisionState::new(
        roster.len(),
        |ordinal| {
            crate::model::label_hash::full_views(
                projected[ordinal].iter().copied(),
                control,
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
        control,
        account,
    )
}

// Go's rangeEval keys each map's output by its labels (engine.go:1597-1610): one label set twice
// at one step fails, at later steps it is one series. A fused map that changes the labels of a
// label-keeping window checks the members it produced, before an outer map can filter them.
pub(super) struct LabelCheck {
    depth: usize,
    classes: super::graph::CollisionState,
}

// Value maps change labels at most twice (All, DropName, DropReserved). The last change has the
// final classes, held inline; an earlier one is boxed only when it has collisions of its own.
pub(super) struct LabelChecks {
    first: Option<AccountedBox<LabelCheck>>,
    last: LabelCheck,
    // The first duplicate of a range, by (depth, tick): Go evaluates the whole window first.
    failed: Option<(usize, i64)>,
}

impl LabelChecks {
    pub(super) fn begin(&mut self) {
        if let Some(first) = &mut self.first {
            first.classes.begin();
        }
        self.last.classes.begin();
    }

    /// The first map depth at which `ordinal` repeats a label set of this tick. `reached`
    /// counts the maps that produced a value for it.
    pub(super) fn duplicate(
        &mut self,
        ordinal: usize,
        reached: usize,
        control: &Control,
    ) -> Result<Option<usize>, ExecutionError> {
        for check in self
            .first
            .as_deref_mut()
            .into_iter()
            .chain([&mut self.last])
        {
            if check.depth < reached && check.classes.duplicate(ordinal, control)? {
                return Ok(Some(check.depth));
            }
        }
        Ok(None)
    }

    /// Classes of equal final labels.
    pub(super) fn output_classes(&self) -> &super::graph::CollisionState {
        &self.last.classes
    }

    /// The map failure that Go raises first: an earlier one, or the duplicate at `depth`.
    pub(super) fn failure(depth: usize, time: i64, run: &mut FoldRun<'_>) -> ExecutionError {
        // Go's call completes its step before rangeEval compares the labels.
        run.map_effects
            .failure_before((depth, time, usize::MAX))
            .unwrap_or_else(|| {
                EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into()
            })
    }

    /// Fails at once on one tick. In a range, Go reads the window's whole range before a map
    /// checks its steps, so a later storage error wins: keep the duplicate for `finish_node`.
    pub(super) fn settle(
        &mut self,
        depth: Option<usize>,
        time: i64,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let Some(depth) = depth else {
            return Ok(());
        };
        if run.plan.map_grid.start_ms != run.plan.map_grid.end_ms {
            self.failed = Some(
                self.failed
                    .map_or((depth, time), |first| first.min((depth, time))),
            );
            Ok(())
        } else if run.range_failure.is_none() {
            // A function failure of the range precedes any map's check.
            Err(Self::failure(depth, time, run))
        } else {
            Ok(())
        }
    }

    pub(super) fn failed(&self) -> bool {
        self.failed.is_some()
    }

    /// The kept duplicate, after the window's own failures.
    pub(super) fn deferred_failure(&self, run: &mut FoldRun<'_>) -> Option<ExecutionError> {
        self.failed
            .map(|(depth, time)| Self::failure(depth, time, run))
    }
}

/// Whether a member has a metadata label besides the name.
fn other_metadata<Q: QueryProvider>(
    roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
    control: &Control,
) -> Result<bool, ExecutionError> {
    for row in roster {
        for index in 0..row.value.label_count() {
            control.check()?;
            let name = row.value.label(index).name;
            if name != b"__name__" && crate::plan::rules::metadata(name) {
                return Ok(true);
            }
        }
    }
    Ok(false)
}

/// Classes of a window's own output labels. With a label-keeping function and fused maps that
/// change the labels, the maps' checks instead.
pub(super) fn window_collisions<Q: QueryProvider>(
    roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
    plan: &Plan,
    run: &mut FoldRun<'_>,
) -> Result<(super::graph::CollisionState, Option<LabelChecks>), ExecutionError> {
    let output = projected_collisions::<Q>(roster, plan, run)?;
    if run.compiled.options.delayed_name_removal
        || plan.operator.labels() != LabelProjection::All
        || !output.has_collisions()
    {
        return Ok((output, None));
    }
    // Each map that changes the labels checks its own classes; the last one has `output`'s.
    // A finer intermediate projection has classes only where the final one has.
    let changes = || {
        run.map_effects
            .applied()
            .scan(LabelProjection::All, |labels, (depth, map)| {
                let next = map.projects(*labels);
                let changed = next != *labels;
                *labels = next;
                Some((depth, next, changed))
            })
            .filter(|&(_, _, changed)| changed)
    };
    if changes().last().map(|(_, labels, _)| labels) != Some(plan.projection) {
        // Not a fused value-map chain these checks describe; keep the window's own rule.
        debug_assert!(false, "fused maps project other labels than the plan");
        return Ok((output, None));
    }
    let mut changes = changes();
    let (Some(first), second, None) = (changes.next(), changes.next(), changes.next()) else {
        debug_assert!(false, "value maps change labels at most twice");
        return Ok((output, None));
    };
    let checks = match second {
        None => LabelChecks {
            first: None,
            last: LabelCheck {
                depth: first.0,
                classes: output,
            },
            failed: None,
        },
        // Without `__type__` or `__unit__` the two projections give the same classes, and a
        // duplicate at the second map implies one at the first: one check suffices.
        Some(_) if !other_metadata::<Q>(roster, run.control)? => LabelChecks {
            first: None,
            last: LabelCheck {
                depth: first.0,
                classes: output,
            },
            failed: None,
        },
        Some(second) => {
            let classes = collisions_at::<Q>(roster, first.1, run.control, run.account)?;
            LabelChecks {
                first: classes.has_collisions().then(|| {
                    AccountedBox::new(
                        LabelCheck {
                            depth: first.0,
                            classes,
                        },
                        &AllocationContext::new(run.account, MemoryKind::Workspace),
                    )
                }),
                last: LabelCheck {
                    depth: second.0,
                    classes: output,
                },
                failed: None,
            }
        }
    };
    Ok((
        super::graph::CollisionState::empty(run.account),
        Some(checks),
    ))
}

pub(super) struct SelectorState<'r, 'q, Q, T: RawSelection = ValueParts>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    members: AccountedVec<Member<'r, RawSelector<T>>>,
    readers: AccountedVec<RawReader<'r, 'q, Q>>,
    collisions: super::graph::CollisionState,
    check_collisions: bool,
    pub(super) output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q, T: RawSelection> SelectorState<'r, 'q, Q, T>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        members: AccountedVec<Member<'r, RawSelector<T>>>,
        check_collisions: bool,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let readers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
        let collisions = selector_collisions::<Q>(roster, run)?;
        if run.plan.statistics_only && !roster.is_empty() {
            let mut headers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
            for _ in roster {
                headers.push(crate::eval::series::selector::HeaderValue::default());
            }
            run.raw_headers = Some(AccountedBox::new(headers, &workspace));
        }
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
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
        bounds: TimeBounds,
        account: &'r QueryAccounting,
        membership: &Memberships<'_>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let bounds = RawSelector::<T>::reader_bounds(&row.value, bounds, plan.schedule.width);
            match crate::eval::series::open_cursor(&row.value, bounds, run.control, account) {
                Ok(reader) => self.readers.push(reader),
                Err(error) => {
                    return Err(plan.arbitrate_group_failure(
                        error.into(),
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        None,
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

    fn advance_members(
        &mut self,
        plan: &Plan,
        membership: &Memberships<'_>,
        time: i64,
        evaluation_time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        for ordinal in 0..self.members.len() {
            if let Err(error) = plan.advance_group_member(
                ordinal,
                &mut self.members[ordinal],
                membership.at(ordinal).name,
                &mut self.readers[ordinal],
                evaluation_time,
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
                    None,
                    run,
                ));
            }
        }
        Ok(())
    }

    pub(super) fn sync_resources(&mut self) {
        for reader in &mut *self.readers {
            reader.sync_resources();
        }
    }

    fn close_readers(&mut self, account: &QueryAccounting) {
        self.sync_resources();
        self.readers = AccountedVec::new(account, MemoryKind::Workspace);
    }
}

impl<'r, 'q: 'r, Q: QueryProvider + 'q> SelectorState<'r, 'q, Q> {
    pub(super) fn resume_mapped(
        &mut self,
        ordinal: usize,
        point: crate::eval::instant_select::ResumePoint<ValueParts>,
    ) {
        self.members[ordinal].restore_mapped(point);
    }

    fn restore_output(
        output: &mut super::graph::TickVector,
        members: &mut [Member<'_, RawSelector>],
    ) {
        for sample in &mut output.samples {
            // Only a selected point carries resume state; empty and absent members restore nothing.
            if let Some((source, point)) = sample.value.take_resume() {
                members[source]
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
        membership: &Memberships<'_>,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<&mut super::graph::TickVector, ExecutionError> {
        let fixed = plan.fixed;
        if fixed.is_none() || self.output.is_none() {
            let evaluation_time =
                fixed.map_or_else(|| time + plan.source_shift_ms(), |fixed| fixed.lookup_ms);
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
            self.advance_members(plan, membership, time, evaluation_time, run, row)?;
            for (ordinal, member) in self.members.iter_mut().enumerate() {
                if let Some(point) = member
                    .input
                    .seed
                    .as_mut()
                    .and_then(crate::eval::instant_select::ProjectedSeed::take_selected)
                {
                    output
                        .samples
                        .push(super::graph::TickSample::selected(ordinal, point));
                }
            }
            if fixed.is_some() {
                // A fixed lookup has no later physical work; release its readers before publication.
                self.close_readers(run.account);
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
}

impl<'r, 'q: 'r, Q: QueryProvider + 'q> SelectorState<'r, 'q, Q, FoldSeed> {
    fn fold_into(
        &mut self,
        aggregate: &mut GroupFold,
        memberships: &Memberships<'_>,
        plan: &Plan,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        let lookup = plan
            .fixed
            .map_or_else(|| time + plan.source_shift_ms(), |fixed| fixed.lookup_ms);
        let mut failure = None;
        for ordinal in 0..self.members.len() {
            let membership = memberships.at(ordinal);
            let group = &mut aggregate.groups[membership.group];
            let work_row = Row::new(row.control, row.account);
            let work = crate::histogram::work::HistogramWork::streaming(&work_row);
            let drop_name = run.plan.projection != LabelProjection::All;
            let mut effect = None;
            let mut exact = |sample: SampleValueRef<'_>| {
                if failure.is_none() {
                    effect =
                        Some(group.add_sample_with(aggregate.operator, sample, drop_name, work));
                }
            };
            let member = &mut self.members[ordinal];
            if let Err(error) = plan.advance_raw_member(
                ordinal,
                member,
                membership.name,
                &mut self.readers[ordinal],
                lookup,
                time,
                false,
                Some(&mut exact),
                row,
                run,
            ) {
                return Err(plan.arbitrate_group_failure(
                    error,
                    ordinal,
                    &mut self.members,
                    &mut self.readers,
                    memberships,
                    None,
                    run,
                ));
            }
            if failure.is_none()
                && effect.is_none()
                && let Some(point) = member.input.seed.as_ref().and_then(ProjectedSeed::selected)
            {
                let (at, _, value) = point.parts();
                match value {
                    FoldSeed::Float(value, _credit) => {
                        effect = Some(group.add_sample_with(
                            aggregate.operator,
                            SampleValueRef::Float(*value),
                            drop_name,
                            work,
                        ));
                    }
                    FoldSeed::Histogram => {
                        let replay = self.readers[ordinal].window(at, row, &mut |point| {
                            if point.sample.time_ms != at
                                || point.sample.value.is_stale()
                                || matches!(point.sample.value, SampleValueRef::Float(_))
                            {
                                return Err(StorageError::Invalid(
                                    "selected histogram changed during replay",
                                )
                                .into());
                            }
                            effect = Some(group.add_sample_with(
                                aggregate.operator,
                                point.sample.value,
                                drop_name,
                                work,
                            ));
                            Ok(ControlFlow::Break(()))
                        });
                        if let Err(error) = replay {
                            failure = Some(error);
                        } else if effect.is_none() {
                            failure = Some(
                                StorageError::Invalid("selected histogram missing during replay")
                                    .into(),
                            );
                        }
                    }
                }
            }
            row.absorb(&work_row);
            if effect.is_some() {
                aggregate.reach(membership.group, ordinal, || ordinal);
            }
            // The complete selector and its duplicate check precede a reduction diagnostic.
            if let Some(result) = effect {
                match result {
                    Ok(Some(note)) => {
                        let name = run.member_name(membership.name, drop_name);
                        if let Err(error) = run.group_annotation(aggregate.root, note, name) {
                            failure = Some(error);
                        }
                    }
                    Ok(None) => {}
                    Err(error) => failure = Some(error.into()),
                }
            }
        }
        if self.check_collisions && self.collisions.has_collisions() {
            let present = self
                .members
                .iter()
                .enumerate()
                .filter_map(|(ordinal, member)| {
                    member.input.seed.as_ref()?.selected().map(|_| ordinal)
                });
            self.collisions.check_ordinals(present, run.control)?;
        }
        if let Some(error) = failure {
            return Err(error);
        }
        Ok(())
    }
}

pub(super) trait SelectionValue: Sized {
    fn tick(
        seed: &mut ProjectedSeed<Self>,
        ordinal: usize,
        terminal: bool,
        run: &FoldRun<'_>,
    ) -> Result<Option<super::graph::TickSample>, ExecutionError>;
}

impl SelectionValue for ValueParts {
    fn tick(
        seed: &mut ProjectedSeed<Self>,
        ordinal: usize,
        terminal: bool,
        _: &FoldRun<'_>,
    ) -> Result<Option<super::graph::TickSample>, ExecutionError> {
        Ok(seed.take_selected().map(|point| {
            if terminal {
                let (time, _, _) = point.parts();
                super::graph::TickSample::computed_value(ordinal, point.into_value(), time)
            } else {
                super::graph::TickSample::selected(ordinal, point)
            }
        }))
    }
}

impl SelectionValue for crate::eval::instant_statistics::OwnedProjection {
    fn tick(
        seed: &mut ProjectedSeed<Self>,
        ordinal: usize,
        _: bool,
        run: &FoldRun<'_>,
    ) -> Result<Option<super::graph::TickSample>, ExecutionError> {
        let Some(point) = seed.selected() else {
            return Ok(None);
        };
        let (time, _, value) = point.parts();
        let owned = OwnedValue::from_sample_checked(
            value.as_ref(),
            run.control,
            run.account,
            MemoryKind::Workspace,
        )?;
        Ok(Some(super::graph::TickSample::computed_value(
            ordinal,
            ValueParts::new(owned, run.account),
            time,
        )))
    }
}

struct ProjectedMember<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::eval::instant_select::Projector,
{
    ordinal: usize,
    reader: Option<RawReader<'r, 'q, Q>>,
    span: SelectorSpan,
    logical: u64,
    seed: Option<ProjectedSeed<P::Value>>,
    projector: P,
}

pub(super) struct ProjectedState<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::eval::instant_select::Projector,
{
    len: usize,
    members: AccountedVec<ProjectedMember<'r, 'q, Q, P>>,
    schedule: crate::eval::series::selector::SelectorSchedule,
    offset_ms: i64,
    fixed: bool,
    fixed_complete: bool,
    // Every projected member advances on the same lookup clock.
    last_lookup: Option<i64>,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q, P> ProjectedState<'r, 'q, Q, P>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
    P: crate::eval::instant_select::Projector<Error = ExecutionError> + Default,
    P::Value: SelectionValue,
{
    fn new(
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            last_lookup: None,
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
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            let reader =
                match crate::eval::series::open_cursor(series, bounds, run.control, run.account) {
                    Ok(reader) => reader,
                    Err(error) => {
                        return Err(self.arbitrate(error.into(), self.members.len(), None, run));
                    }
                };
            self.members.push(ProjectedMember {
                ordinal,
                reader: Some(reader),
                span,
                logical: 0,
                seed: None,
                projector: P::default(),
            });
        }
        Ok(())
    }

    fn lookup(
        member: &mut ProjectedMember<'r, 'q, Q, P>,
        schedule: crate::eval::series::selector::SelectorSchedule,
        previous: Option<i64>,
        lookup: i64,
        row: &mut Row,
        run: &FoldRun<'_>,
    ) -> Result<u64, ExecutionError> {
        let reader = member.reader.as_mut().expect("live projected reader");
        let seed = member
            .seed
            .take()
            .map(|seed| (previous.expect("projected selector seed"), seed));
        let window = crate::eval::instant_select::InstantWindow::for_selector(
            lookup,
            schedule.lookback_ms,
            member.span,
            TimeBounds {
                start_ms: reader.bounds().start_ms,
                end_ms: lookup,
            },
            false,
        );
        let state =
            crate::eval::series::visit_once_row(reader, window, row, &mut member.projector, seed)?;
        let units = state.selected().map_or(0, |point| point.units());
        row.samples_read(units);
        crate::base::statistics::add_units(&mut member.logical, units, run.account);
        member.seed = Some(state);
        Ok(units)
    }

    fn arbitrate(
        &mut self,
        error: ExecutionError,
        failed: usize,
        through: Option<i64>,
        run: &mut FoldRun<'_>,
    ) -> ExecutionError {
        let (winner, error) = first_member_failure(error, failed, |index| {
            let member = &mut self.members[index];
            let mut last = through;
            while last != Some(self.schedule.end_ms) {
                let next = match last {
                    None => self.schedule.start_ms,
                    Some(last) => last
                        .checked_add(self.schedule.step_ms)
                        .filter(|&t| t <= self.schedule.end_ms)
                        .ok_or(StorageError::Invalid("invalid selector drain schedule"))?,
                };
                let mut row = Row::new(run.control, run.account);
                row.begin()?;
                let units = Self::lookup(member, self.schedule, last, next, &mut row, run)?;
                run.progress.add(units);
                member
                    .reader
                    .as_mut()
                    .expect("live projected reader")
                    .sync_resources();
                row.end();
                last = Some(next);
            }
            Ok(())
        });
        if !group_error_bypasses_arbiter(&error) {
            let mut total = 0;
            // A fixed value lookup is private until its invariant child returns.
            if !self.fixed {
                for member in self.members.iter().take(winner + 1) {
                    crate::base::statistics::add_units(&mut total, member.logical, run.account);
                }
            }
            run.progress.fail(total);
        }
        error
    }

    fn evaluate(
        &mut self,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        row.work(1);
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
        let mut output = self.output.take().expect("projected output");
        output.samples.clear();
        // Acquire the whole tick before transferring selected points to its consumer.
        // Earlier seeds remain available for ordinal arbitration if a peer fails.
        for (index, member) in self.members.iter_mut().enumerate() {
            match Self::lookup(member, self.schedule, self.last_lookup, lookup, row, run) {
                Ok(units) => run.progress.add(units),
                Err(error) => return Err(self.arbitrate(error, index, Some(lookup), run)),
            }
        }
        self.last_lookup = Some(lookup);
        for member in &mut *self.members {
            if let Some(sample) = P::Value::tick(
                member.seed.as_mut().expect("acquired selector"),
                member.ordinal,
                self.fixed || lookup == self.schedule.end_ms,
                run,
            )? {
                output.samples.push(sample);
            }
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

impl<'r, 'q: 'r, Q: QueryProvider + 'q>
    ProjectedState<'r, 'q, Q, crate::eval::series::selector::FullValue>
{
    fn resume_member(
        members: &mut [ProjectedMember<'r, 'q, Q, crate::eval::series::selector::FullValue>],
        ordinal: usize,
        point: crate::eval::instant_select::ResumePoint<ValueParts>,
    ) -> Result<(), ExecutionError> {
        // Clipped spans can leave holes in the otherwise positional roster.
        let position = if members.get(ordinal).is_some_and(|m| m.ordinal == ordinal) {
            ordinal
        } else {
            members
                .binary_search_by_key(&ordinal, |member| member.ordinal)
                .map_err(|_| ExecutionError::Internal)?
        };
        members[position]
            .seed
            .as_mut()
            .ok_or(ExecutionError::Internal)?
            .restore_selected(point);
        Ok(())
    }

    fn resume_output(&mut self) -> Result<(), ExecutionError> {
        for sample in &mut self
            .output
            .as_mut()
            .expect("direct selector output")
            .samples
        {
            if let Some((source, point)) = sample.value.take_resume() {
                Self::resume_member(&mut self.members, source, point)?;
            }
        }
        Ok(())
    }
}

pub(super) enum DirectState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    Full(ProjectedState<'r, 'q, Q, crate::eval::series::selector::FullValue>),
    Statistics(
        ProjectedState<
            'r,
            'q,
            Q,
            crate::eval::instant_statistics::ScheduledProjection<ExecutionError>,
        >,
    ),
}

impl<'r, 'q, Q> DirectState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            Self::Full(state) => {
                if !state.fixed_complete {
                    state.resume_output()?;
                }
                state.evaluate(time, run, row)
            }
            Self::Statistics(state) => state.evaluate(time, run, row),
        }
    }

    pub(super) fn resume_mapped(
        &mut self,
        ordinal: usize,
        point: crate::eval::instant_select::ResumePoint<ValueParts>,
    ) -> Result<(), ExecutionError> {
        let Self::Full(state) = self else {
            return Err(ExecutionError::Internal);
        };
        ProjectedState::resume_member(&mut state.members, ordinal, point)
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

type DirectClock<'r, 'q, Q> = crate::eval::series::selector::ClockMember<
    CursorSource<<crate::plan::catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>,
>;

pub(super) struct ClockState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    len: usize,
    members: AccountedVec<(usize, SelectorSpan, Option<DirectClock<'r, 'q, Q>>)>,
    schedule: crate::eval::series::selector::SelectorSchedule,
    offset_ms: i64,
    fixed: bool,
    fixed_complete: bool,
    /// The samples that the ticks after a fixed lookup read again.
    repeated_reads: u64,
    failure: Option<ExecutionError>,
    require_complete: bool,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> ClockState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
        direct: &super::graph::DirectSpec,
        plan: &Plan,
        publish_partial: bool,
        run: &mut FoldRun<'r>,
    ) -> Result<Self, ExecutionError> {
        let collisions = selector_collisions::<Q>(roster, run)?;
        let require_complete = !publish_partial
            || (direct.schedule.start_ms == direct.schedule.end_ms && collisions.has_collisions());
        Ok(Self {
            len: roster.len(),
            members: AccountedVec::new(run.account, MemoryKind::Workspace),
            schedule: direct.schedule,
            offset_ms: direct.offset_ms,
            fixed: plan.fixed.is_some(),
            fixed_complete: false,
            repeated_reads: 0,
            failure: None,
            require_complete,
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
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            let member = crate::eval::series::selector::open_clock_member(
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
            row.samples_read(self.repeated_reads);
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
                    sample.value.set_start(point.start_time_ms);
                    output.samples.push(sample);
                    run.progress.add(1);
                }
            }
            if run.plan.fixed.is_some_and(|fixed| fixed.reads_per_tick) {
                self.repeated_reads = output.samples.len() as u64;
            }
        } else {
            for (ordinal, _, member) in &mut *self.members {
                let member = member.as_mut().expect("moving clock member");
                let result = member.visit(lookup, row, |_, point, units| {
                    let mut sample =
                        super::graph::TickSample::synthetic_float(*ordinal, 0.0, point.time_ms);
                    sample.value.set_start(point.start_time_ms);
                    output.samples.push(sample);
                    run.progress.add(units);
                    Ok(())
                });
                if let Err(error) = result {
                    if self.require_complete {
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
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    ordinal: usize,
    reader: Option<RawReader<'r, 'q, Q>>,
    forward: Option<AccountedBox<window::special::MovingSpecial>>,
    decoder: Option<crate::histogram::stats::StatisticsDecoder>,
}

pub(super) struct SmoothState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
    members: AccountedVec<SmoothMember<'r, 'q, Q>>,
    schedule: crate::eval::series::selector::SelectorSchedule,
    offset_ms: i64,
    lookback_ns: i64,
    scan: Option<MovingScan>,
    interval: Option<crate::eval::series::MatrixInterval>,
    statistics_only: bool,
    fixed: bool,
    fixed_complete: bool,
    collisions: super::graph::CollisionState,
    output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> SmoothState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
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
            let mut forward = (!self.statistics_only
                || window::special::MovingSpecial::disjoint(&scan))
            .then(|| {
                AccountedBox::new(
                    window::special::MovingSpecial::new(&scan),
                    &AllocationContext::new(run.account, MemoryKind::Workspace),
                )
            });
            let Some((reader, _)) = crate::eval::series::open_window_cursor(
                &row.value,
                run.scope.data_bounds,
                interval,
                self.statistics_only,
                run.control,
                run.account,
                |sample, row| {
                    if let Some(forward) = &mut forward {
                        forward.seed(sample, &scan, row);
                    }
                    Ok(())
                },
            )?
            else {
                continue;
            };
            self.members.push(SmoothMember {
                ordinal,
                reader: Some(reader),
                forward,
                decoder: scan
                    .statistics_only
                    .then(crate::histogram::stats::StatisticsDecoder::default),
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
                let (mut result, _, release_from) = if let Some(forward) = &mut member.forward {
                    forward.advance(
                        &scan,
                        WindowOperator::SmoothedSelector,
                        reader,
                        tick,
                        None,
                        row,
                        &mut run.work,
                    )?
                } else {
                    scan.advance_tick(reader, tick, &mut member.decoder, false, row)?;
                    let released = next.and_then(|next| {
                        reader
                            .scanned_to()
                            .map(|scanned| (next - scan.schedule.width).min(scanned))
                    });
                    scan.evaluate_tick(
                        WindowOperator::SmoothedSelector,
                        reader,
                        tick,
                        None,
                        released,
                        row,
                        run.control,
                        run.account,
                        &mut run.work,
                    )?
                };
                let released = next.and_then(|next| {
                    reader
                        .scanned_to()
                        .map(|scanned| (next - scan.schedule.width).min(scanned))
                });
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
            let input = crate::functions::range::extended::smooth_input(
                lookup,
                self.lookback_ns,
                Some(run.scope.data_bounds),
            );
            for (ordinal, series_row) in self.roster.iter().enumerate() {
                run.control.check()?;
                run.account.work(1);
                let result = crate::eval::series::selector::smooth_once(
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
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    members: AccountedVec<Member<'r, WindowInput>>,
    readers: AccountedVec<RawReader<'r, 'q, Q>>,
    collisions: super::graph::CollisionState,
    pub(super) label_checks: Option<LabelChecks>,
    pub(super) duplicate: bool,
    pub(super) operands: RangeOperands,
    fixed_complete: bool,
    pub(super) fold_into_parent: bool,
    ordinals: Option<AccountedVec<usize>>,
    len: usize,
    pub(super) output: Option<super::graph::TickVector>,
}

impl<'r, 'q, Q> WindowState<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        roster: &[crate::plan::catalog::OwnedSeries<'q, Q>],
        members: AccountedVec<Member<'r, WindowInput>>,
        spec: &super::graph::WindowSpec,
        fold: bool,
        run: &mut FoldRun<'_>,
    ) -> Result<Self, ExecutionError> {
        let plan = &spec.plan;
        let account = run.account;
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let (collisions, label_checks) = if run.compiled.options.delayed_name_removal {
            (super::graph::CollisionState::empty(account), None)
        } else {
            window_collisions::<Q>(roster, plan, run)?
        };
        let fold_into_parent = fold && !collisions.has_collisions();
        Ok(Self {
            output: Some(super::graph::TickVector::with_capacity(
                0,
                if fold_into_parent { 0 } else { roster.len() },
                account,
            )),
            members,
            readers: AccountedVec::with_capacity_in(roster.len(), Some(&workspace)),
            collisions,
            label_checks,
            duplicate: false,
            operands: spec.operands.clone(),
            fixed_complete: false,
            fold_into_parent,
            ordinals: None,
            len: roster.len(),
        })
    }

    pub(super) fn len(&self) -> usize {
        self.len
    }

    fn source_ordinal(ordinals: Option<&[usize]>, ordinal: usize) -> usize {
        ordinals.map_or(ordinal, |ordinals| ordinals[ordinal])
    }

    pub(super) fn open_readers(
        &mut self,
        spec: &super::graph::WindowSpec,
        roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
        bounds: TimeBounds,
        account: &'r QueryAccounting,
        membership: &Memberships<'_>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let plan = &spec.plan;
        // With @ on a subquery, its clock runs on past the fixed time (engine.go:1982), but the
        // query reads no data after it: every window here can lie beyond the data.
        if bounds.start_ms > bounds.end_ms {
            self.members.clear();
            self.ordinals = Some(AccountedVec::new(account, MemoryKind::Workspace));
            return Ok(());
        }
        if let Some(initial) = spec.initial_matrix {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut readers = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
            let mut keep = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
            let mut ordinals = AccountedVec::with_capacity_in(roster.len(), Some(&workspace));
            for (ordinal, row) in roster.iter().enumerate() {
                run.control.check()?;
                let bounds = WindowInput::reader_bounds(&row.value, bounds, plan.schedule.width);
                match crate::eval::series::open_window_cursor(
                    &row.value,
                    bounds,
                    initial,
                    plan.statistics_only,
                    run.control,
                    account,
                    |sample, row| {
                        match &mut self.members[ordinal].input.state {
                            WindowInputState::HeaderWindow(fold) => fold.seed(sample, row),
                            WindowInputState::Special(special) => {
                                special.seed(sample, &plan.series_scan(), row)
                            }
                            WindowInputState::Anchored(anchored) => {
                                anchored.seed(sample, &plan.series_scan(), row)
                            }
                            _ => {}
                        }
                        Ok(())
                    },
                )? {
                    Some((reader, primed)) => {
                        self.members[ordinal].input.primed = primed;
                        readers.push(reader);
                        ordinals.push(ordinal);
                        keep.push(true);
                    }
                    None => keep.push(false),
                }
            }
            let mut ordinal = 0;
            self.members.retain(|_| {
                let retain = keep[ordinal];
                ordinal += 1;
                retain
            });
            self.readers = readers;
            self.ordinals = Some(ordinals);
            return Ok(());
        }
        for (ordinal, row) in roster.iter().enumerate() {
            run.control.check()?;
            let bounds = WindowInput::reader_bounds(&row.value, bounds, plan.schedule.width);
            match crate::eval::series::open_cursor(&row.value, bounds, run.control, account) {
                Ok(reader) => self.readers.push(reader),
                Err(error) if plan.dynamic_smoothing() => {
                    run.range_error(ordinal, i64::MIN, error.into())?;
                    break;
                }
                Err(error) => {
                    return Err(plan.arbitrate_group_failure(
                        error.into(),
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        self.ordinals.as_deref(),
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
        membership: &Memberships<'_>,
        time: i64,
        mut aggregate: Option<&mut AggregateState<'_, '_>>,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<&mut super::graph::TickVector, ExecutionError> {
        let plan = &spec.plan;
        let request_time = time;
        if self.fixed_complete {
            let output = self.output.as_mut().expect("window output");
            output.set_computed_time(request_time);
            return Ok(output);
        }
        let time = request_time
            .checked_add(plan.source_shift_ms())
            .ok_or(StorageError::Invalid("invalid window source schedule"))?;
        let ordinals = self.ordinals.as_deref();
        let numeric = match plan.operator {
            Operator::Numeric(window) => Some(numeric::at_time(
                window,
                request_time,
                &mut self.operands,
                run.control,
                run.account,
            )?),
            _ => None,
        };
        let repeat = plan.fixed.is_some_and(|fixed| !fixed.per_tick) && self.operands.is_empty();
        let last_read = repeat || time == plan.last;
        let output = self.output.as_mut().expect("window output");
        output.samples.clear();
        if let Some(checks) = &mut self.label_checks {
            checks.begin();
        }
        let mut repeated: Option<usize> = None;
        for ordinal in 0..self.members.len() {
            let source = Self::source_ordinal(ordinals, ordinal);
            if !run.visit_range_member(source) {
                break;
            }
            let advance = (|| {
                if let Some(window) = numeric {
                    let mut value = None;
                    let mut reached = None;
                    let evaluation_time = plan.fixed.map_or(time, |fixed| fixed.lookup_ms);
                    let range = TimeBounds {
                        start_ms: (evaluation_time - plan.schedule.width + 1)
                            .max(self.readers[ordinal].bounds().start_ms),
                        end_ms: evaluation_time.min(self.readers[ordinal].bounds().end_ms),
                    };
                    if range.start_ms <= range.end_ms {
                        let grid = Grid {
                            start_ms: plan.source_ticks().start_ms,
                            end_ms: evaluation_time,
                            interval_ms: plan.schedule.step_ms,
                        };
                        let (mut result, units) = if let WindowInputState::Regression(state) =
                            &mut self.members[ordinal].input.state
                        {
                            numeric::MovingRegression::advance(
                                state,
                                &plan.series_scan(),
                                window,
                                &mut self.readers[ordinal],
                                evaluation_time,
                                request_time,
                                row,
                                &mut run.work,
                            )?
                        } else {
                            numeric::ranked_window(
                                plan.statistics_only,
                                numeric::Input::stored(plan),
                                window,
                                &mut self.readers[ordinal],
                                grid,
                                request_time,
                                range,
                                row,
                                run.control,
                                run.account,
                                &mut run.work,
                                &mut run.numeric_scratch,
                            )?
                        };
                        let name = membership.at(source).name;
                        run.annotations(&result, Some(window.parameters[0]), name)?;
                        let before = run.progress.units();
                        let produced = run.value_reaching(
                            source,
                            request_time,
                            result.value.as_ref().map(OwnedValue::as_ref),
                            units,
                            name,
                            self.members[ordinal].state,
                            |_| Ok(Bytes::Borrowed(name)),
                        );
                        crate::base::statistics::add_units(
                            &mut self.members[ordinal].logical,
                            run.progress.units().saturating_sub(before),
                            run.account,
                        );
                        let (produced, at) = produced?;
                        reached = at;
                        if let Some(produced) = produced {
                            let parts = match produced {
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
                                        crate::histogram::work::HistogramWork::streaming(row),
                                    )?;
                                    let float_samples = crate::base::statistics::hold_float(
                                        run.account,
                                        value.as_ref(),
                                    );
                                    ValueParts {
                                        value,
                                        float_samples,
                                    }
                                }
                            };
                            value = Some(parts);
                        }
                    }
                    self.members[ordinal].examined(
                        source,
                        plan.fixed
                            .map_or(evaluation_time, |_| plan.last.max(evaluation_time)),
                        false,
                        run,
                    )?;
                    let next = evaluation_time.checked_add(plan.schedule.step_ms);
                    if plan.fixed.is_none()
                        && let Some(scanned) = self.readers[ordinal].scanned_to()
                    {
                        let through =
                            next.map_or(scanned, |next| (next - plan.schedule.width).min(scanned));
                        if self.readers[ordinal]
                            .keep_from()
                            .is_some_and(|first| first <= through)
                        {
                            crate::eval::series::Vector::release(
                                &mut self.readers[ordinal],
                                through.saturating_add(1),
                                row,
                            )?;
                        }
                    }
                    Ok((value, reached))
                } else {
                    plan.advance_window_member(
                        source,
                        &mut self.members[ordinal],
                        membership.at(source).name,
                        &mut self.readers[ordinal],
                        time,
                        request_time,
                        false,
                        row,
                        run,
                    )
                }
            })();
            let result = advance.and_then(|(value, reached)| {
                if last_read {
                    self.readers[ordinal].close(row)?;
                }
                if let Some(value) = value {
                    let drop_name = plan.marks_name_drop();
                    // A float prefix of SUM/AVG cannot raise diagnostics. Keep the first
                    // histogram and the suffix together until the child has completed.
                    if let Some(parent) = aggregate.as_deref_mut() {
                        if matches!(value.value.as_ref(), SampleValueRef::Float(_)) {
                            parent.add(source, &value.value, drop_name, run, row)?;
                            return Ok(reached);
                        }
                        aggregate = None;
                    }
                    let mut sample =
                        super::graph::TickSample::computed_value(source, value, request_time);
                    sample.drop_name = drop_name;
                    output.samples.push_with_capacity_hint(sample, self.len);
                }
                Ok(reached)
            });
            let reached = match result {
                Ok(reached) => reached,
                Err(error) => {
                    if numeric.is_some() {
                        run.range_error(source, request_time, error)?;
                        break;
                    }
                    return Err(plan.arbitrate_group_failure(
                        error,
                        ordinal,
                        &mut self.members,
                        &mut self.readers,
                        membership,
                        ordinals,
                        run,
                    ));
                }
            };
            // Go checks the function's matrix, then each map's output, before a later map filters it.
            if let Some(reached) = reached {
                self.duplicate |= self.collisions.conflicting_series(source, run.control)?;
                if let Some(checks) = &mut self.label_checks
                    && let Some(depth) = checks.duplicate(source, reached, run.control)?
                {
                    repeated = Some(repeated.map_or(depth, |first| first.min(depth)));
                }
            }
        }
        if let Some(failure) = &run.range_failure {
            let mut credits = 0;
            for (ordinal, member) in self.members.iter().enumerate() {
                if Self::source_ordinal(ordinals, ordinal) > failure.ordinal {
                    break;
                }
                crate::base::statistics::add_units(&mut credits, member.logical, run.account);
            }
            run.progress.fail(credits);
        }
        if let Some(checks) = &mut self.label_checks {
            checks.settle(repeated, request_time, run)?;
        }
        if repeat {
            self.readers.clear();
        }
        output.set_request_time(request_time);
        if self.duplicate || self.label_checks.as_ref().is_some_and(LabelChecks::failed) {
            output.samples.clear();
        }
        self.fixed_complete = repeat;
        Ok(output)
    }

    pub(super) fn sync_resources(&mut self) {
        for reader in &mut *self.readers {
            reader.sync_resources();
        }
    }
}

/// The groups of an aggregation and what it keeps from step to step.
pub(super) struct GroupFold {
    operator: TokenKind,
    root: NodeId,
    fixed: bool,
    one_step: bool,
    /// One for each descriptor, empty between two steps.
    groups: AccountedVec<Group>,
    /// The groups that the samples of this step have reached, in that order. A query can know many
    /// more groups than have a sample at one step, so a step does not visit the others.
    reached: AccountedVec<usize>,
    pub(super) first: super::graph::FirstMembers,
    pub(super) output: Option<super::graph::TickVector>,
}

impl GroupFold {
    fn new(
        root: NodeId,
        fixed: bool,
        one_step: bool,
        first: super::graph::FirstMembers,
        run: &FoldRun<'_>,
    ) -> Self {
        let operator = match &run.compiled.expression.arena[root].expression {
            Expr::Aggregate { operator, .. } => *operator,
            _ => unreachable!("graph aggregate"),
        };
        Self {
            operator,
            root,
            fixed,
            one_step,
            groups: AccountedVec::new(run.account, MemoryKind::Workspace),
            reached: AccountedVec::new(run.account, MemoryKind::Workspace),
            first,
            output: None,
        }
    }

    fn grow(&mut self, count: usize) {
        self.groups
            .extend((self.groups.len()..count).map(|_| Group::new()));
    }

    fn reach(&mut self, group: usize, member: usize, key: impl FnOnce() -> usize) {
        if self.groups[group].reach() {
            self.reached.push(group);
        }
        self.first.reach(group, member, key);
    }

    fn add(
        &mut self,
        member: Membership<&[u8]>,
        ordinal: usize,
        key: impl FnOnce() -> usize,
        value: &OwnedValue,
        drop_name: bool,
        run: &mut FoldRun<'_>,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        self.reach(member.group, ordinal, key);
        let annotation = self.groups[member.group].add_with(
            self.operator,
            value,
            drop_name,
            crate::histogram::work::HistogramWork::streaming(row),
        )?;
        if let Some(kind) = annotation {
            let name = run.member_name(member.name, drop_name);
            run.group_annotation(self.root, kind, name)?;
        }
        Ok(())
    }

    /// `key` gives the place of a member in the input matrix.
    fn evaluate(
        &mut self,
        descriptors: &[GroupDescriptor],
        membership: &Memberships<'_>,
        input: &super::graph::TickVector,
        key: impl Fn(usize) -> usize,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.evaluate_with(descriptors, time, run, |fold, run| {
            for sample in &input.samples {
                fold.add(
                    membership.at(sample.ordinal),
                    sample.ordinal,
                    || key(sample.ordinal),
                    sample.value.owned(),
                    sample.drop_name,
                    run,
                    row,
                )?;
            }
            fold.first.settle(&key, run.control)?;
            Ok(())
        })
    }

    fn evaluate_with(
        &mut self,
        descriptors: &[GroupDescriptor],
        time: i64,
        run: &mut FoldRun<'_>,
        fold: impl FnOnce(&mut Self, &mut FoldRun<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        if !self.fixed || self.output.is_none() {
            let mut reuse = self.output.take();
            if let Some(output) = &mut reuse {
                output.samples.clear();
            }
            fold(self, run)?;
            let mut output = reuse.unwrap_or_else(|| {
                super::graph::TickVector::with_capacity(time, self.groups.len(), run.account)
            });
            self.finish(descriptors, time, run, &mut output)?;
            self.output = Some(output);
        }
        self.output
            .as_mut()
            .expect("evaluated aggregate")
            .set_computed_time(time);
        Ok(())
    }

    /// Publishes the groups that have a result, and empties all that a sample has reached.
    fn finish(
        &mut self,
        descriptors: &[GroupDescriptor],
        time: i64,
        run: &mut FoldRun<'_>,
        output: &mut super::graph::TickVector,
    ) -> Result<(), ExecutionError> {
        // Go numbers groups by their first series in the input matrix (`rangeEvalAgg`), which on a
        // one-step grid holds only the series with a sample at that step. Descriptors follow storage
        // order, so there a group whose first stored series is absent would move ahead.
        if !self.one_step && !self.reached.is_sorted() {
            // One pass over all groups costs less than a sort, unless few of them have a sample.
            if self.reached.len() >= self.groups.len() / 16 {
                self.reached.clear();
                self.reached
                    .extend((0..self.groups.len()).filter(|&i| self.groups[i].is_reached()));
            } else {
                crate::support::heap_sort::sort(
                    &mut self.reached,
                    run.control,
                    run.account,
                    Ord::cmp,
                )?;
            }
        }
        for &i in &self.reached {
            let group = std::mem::replace(&mut self.groups[i], Group::new());
            if !group.seen {
                continue;
            }
            let (sample, annotation) = group.finish(
                &descriptors[i].labels,
                i,
                self.operator,
                time,
                run.control,
                run.account,
            )?;
            if let Some(kind) = annotation {
                run.group_annotation(self.root, kind, b"")?;
            }
            if let Some(sample) = sample {
                output
                    .samples
                    .push(super::graph::TickSample::computed(sample));
            }
        }
        self.reached.clear();
        Ok(())
    }
}

/// An aggregation whose groups are known before the first step.
pub(super) struct AggregateState<'d, 'r> {
    pub(super) descriptors: &'d [GroupDescriptor],
    membership: &'d Memberships<'r>,
    pub(super) fold: GroupFold,
    pub(super) collisions: Option<super::graph::CollisionState>,
}

impl<'d, 'r> AggregateState<'d, 'r> {
    pub(super) fn group_of(&self, ordinal: usize) -> usize {
        self.membership.at(ordinal).group
    }

    pub(super) fn new(
        root: NodeId,
        fixed: bool,
        one_step: bool,
        first: super::graph::FirstMembers,
        cleanup: bool,
        descriptors: &'d [GroupDescriptor],
        membership: &'d Memberships<'r>,
        run: &mut FoldRun<'_>,
    ) -> Result<Self, ExecutionError> {
        let mut fold = GroupFold::new(root, fixed, one_step, first, run);
        fold.grow(descriptors.len());
        let collisions = cleanup
            .then(|| {
                super::graph::CollisionState::new(
                    descriptors.len(),
                    |ordinal| {
                        crate::model::label_hash::full(
                            &descriptors[ordinal].labels,
                            run.control,
                            run.account,
                        )
                        .map_err(Into::into)
                    },
                    |left, right| Ok(descriptors[left].labels.same(&descriptors[right].labels)),
                    run.control,
                    run.account,
                )
            })
            .transpose()?;
        Ok(Self {
            descriptors,
            membership,
            fold,
            collisions,
        })
    }

    pub(super) fn len(&self) -> usize {
        self.descriptors.len()
    }

    fn add(
        &mut self,
        ordinal: usize,
        value: &OwnedValue,
        drop_name: bool,
        run: &mut FoldRun<'_>,
        row: &Row,
    ) -> Result<(), ExecutionError> {
        self.fold.add(
            self.membership.at(ordinal),
            ordinal,
            || ordinal,
            value,
            drop_name,
            run,
            row,
        )
    }

    pub(super) fn evaluate(
        &mut self,
        input: &super::graph::TickVector,
        key: impl Fn(usize) -> usize,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.fold.evaluate(
            self.descriptors,
            self.membership,
            input,
            key,
            time,
            run,
            row,
        )
    }

    pub(super) fn evaluate_selector<Q: QueryProvider>(
        &mut self,
        input: &mut SelectorState<'_, '_, Q, FoldSeed>,
        plan: &Plan,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.fold
            .evaluate_with(self.descriptors, time, run, |fold, run| {
                input.fold_into(fold, self.membership, plan, time, run, row)?;
                if fold.fixed
                    || (plan.fixed.is_none() && time + plan.source_shift_ms() == plan.last)
                {
                    input.close_readers(run.account);
                }
                Ok(())
            })
    }
}

// Prometheus separates fields with 0xff for grouping, even when a value contains that byte.
fn grouping_bytes<'a>(labels: impl Iterator<Item = LabelRef<'a>>) -> impl Iterator<Item = u8> {
    labels.flat_map(|label| {
        [label.name, &[0xff], label.value, &[0xff]]
            .into_iter()
            .flatten()
            .copied()
    })
}

fn raw_labels(labels: &OwnedLabels) -> impl Iterator<Item = LabelRef<'_>> {
    labels.0.iter().map(|label| LabelRef {
        name: &label.name,
        value: &label.value,
    })
}

fn same_group_key<'a>(
    prior: &OwnedLabels,
    labels: impl Iterator<Item = LabelRef<'a>>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, Interrupted> {
    let mut left = grouping_bytes(raw_labels(prior));
    let mut right = grouping_bytes(labels);
    loop {
        control.check()?;
        account.work(1);
        for _ in 0..256 {
            match (left.next(), right.next()) {
                (Some(a), Some(b)) if a == b => {}
                (None, None) => return Ok(true),
                _ => return Ok(false),
            }
        }
    }
}

/// An aggregation whose input finds its series during the evaluation.
pub(super) struct ComputedAggregateState {
    pub(super) descriptors: AccountedVec<GroupDescriptor>,
    membership: Memberships<'static>,
    positions: crate::support::position_index::PositionIndex,
    pub(super) fold: GroupFold,
}

impl ComputedAggregateState {
    pub(super) fn group_of(&self, ordinal: usize) -> usize {
        self.membership.at(ordinal).group
    }

    pub(super) fn new(
        root: NodeId,
        fixed: bool,
        one_step: bool,
        first: super::graph::FirstMembers,
        run: &FoldRun<'_>,
    ) -> Self {
        let account = run.account;
        Self {
            descriptors: AccountedVec::new(account, MemoryKind::Workspace),
            membership: Memberships::Owned(AccountedVec::new(account, MemoryKind::Workspace)),
            positions: crate::support::position_index::PositionIndex::new(account),
            fold: GroupFold::new(root, fixed, one_step, first, run),
        }
    }

    pub(super) fn len(&self) -> usize {
        self.descriptors.len()
    }

    pub(super) fn rebind(
        &mut self,
        children: AccountedVec<crate::plan::descriptors::Descriptor>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let Memberships::Owned(membership) = &mut self.membership else {
            unreachable!("computed names are owned");
        };
        for child in children {
            if !child.available() {
                membership.push(Membership {
                    group: usize::MAX,
                    name: AccountedVec::new(run.account, MemoryKind::Workspace),
                });
                continue;
            }
            Plan::append_computed_group_member(
                self.fold.root,
                &GroupDescriptor {
                    hash: child.hash,
                    labels: child.labels,
                },
                &mut self.descriptors,
                membership,
                &mut self.positions,
                run,
            )?;
        }
        self.fold.grow(self.descriptors.len());
        Ok(())
    }

    pub(super) fn evaluate(
        &mut self,
        input: &super::graph::TickVector,
        key: impl Fn(usize) -> usize,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        self.fold.evaluate(
            &self.descriptors,
            &self.membership,
            input,
            key,
            time,
            run,
            row,
        )
    }
}

/// Earlier series must finish before a recoverable failure from a later series wins.
fn first_member_failure(
    error: ExecutionError,
    failed: usize,
    mut finish: impl FnMut(usize) -> Result<(), ExecutionError>,
) -> (usize, ExecutionError) {
    if !group_error_bypasses_arbiter(&error) {
        for earlier in 0..failed {
            if let Err(earlier_error) = finish(earlier) {
                return (earlier, earlier_error);
            }
        }
    }
    (failed, error)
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
    /// Go builds the answer of `absent_over_time` from its argument's matchers, before it checks
    /// the matrix for equal label sets (engine.go:2473), so its members may share labels.
    pub(super) fn reports_absence(&self, query: &CompiledQuery) -> bool {
        matches!(&query.expression.arena[self.fold].expression,
            Expr::Call { function: Some(function), .. } if function.name == "absent_over_time")
    }

    pub(super) fn delays_window_group_labels(&self, delayed: bool) -> bool {
        // The labels kept for a parent can still carry the range function's removal mark.
        delayed
            && self.aggregate.is_some()
            && matches!(self.operator, Operator::Window(_))
            && self.operator.labels() != LabelProjection::All
    }

    fn advance_raw_member<T: RawSelection, S: SeriesSource>(
        &self,
        ordinal: usize,
        member: &mut Member<'_, RawSelector<T>>,
        name: &[u8],
        reader: &mut SeriesReader<S>,
        time: i64,
        publish_time: i64,
        discard_pending: bool,
        mut exact: Option<&mut dyn FnMut(SampleValueRef<'_>)>,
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
            let window = crate::eval::instant_select::InstantWindow::for_selector(
                tick,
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
            let state = T::lookup(ordinal, reader, window, seed, exact.take(), row, run)?;
            row.samples_read(state.selected().map_or(0, |point| point.units()));
            if tick == self.source_ticks().end_ms
                && let Some(headers) = &mut run.raw_headers
            {
                // Inference needs the full predecessor only while this member has a future lookup.
                crate::eval::instant_select::Projector::clear(&mut headers[ordinal]);
            }
            let before = run.progress.units();
            T::credit(ordinal, publish_time, name, &state, run)?;
            crate::base::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            member.restore_raw(state);
            // Fixed input has one lookup, also where the failure-only drain asks for another time.
            member.examined(
                ordinal,
                fixed.map_or(tick, |_| time.max(tick)),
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
        publish_time: i64,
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
            publish_time,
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
        publish_time: i64,
        discard_pending: bool,
        row: &mut Row,
        run: &mut FoldRun<'_>,
    ) -> Result<(Option<ValueParts>, Option<usize>), ExecutionError> {
        let mut output = None;
        let mut reached = None;
        let scan = self.series_scan();
        let fixed = self.fixed.map(|fixed| fixed.lookup_ms);
        let per_tick = self.fixed.is_some_and(|fixed| fixed.per_tick);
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
            let operator = member.input.operator;
            let first = reader.bounds().start_ms;
            if let Some(units) = member.input.primed.take_if(|_| first <= tick)
                && first > tick - scan.schedule.width
            {
                row.samples_read(units.get().into());
            }
            let nominal_end = match operator {
                WindowOperator::Rolling(RollingOperator::Extended { smoothed, .. }) => {
                    Some(self.schedule.extended_window(tick, smoothed).end_ms)
                }
                WindowOperator::Rolling(RollingOperator::Extrapolated { .. })
                | WindowOperator::Transitions { anchored: true, .. } => Some(tick),
                _ => None,
            };
            let range_clock = nominal_end.map(|end| {
                let (request, offset) = run.rate_clock(self, end);
                // A window read once measures its range from each request tick, as Go's enh.Ts.
                (if per_tick { publish_time } else { request }, offset)
            });
            let forward = match &mut member.input.state {
                WindowInputState::Endpoint(endpoint) => {
                    Some(endpoint.advance(&scan, reader, tick, row, &mut run.work)?)
                }
                WindowInputState::Regression(_) => {
                    // A numeric peer-open failure drains only the reached source prefix.
                    scan.advance_tick(reader, tick, &mut None, true, row)?;
                    None
                }
                WindowInputState::Transition(state) => {
                    Some(window::transitions::Transitions::advance(
                        state,
                        &scan,
                        operator,
                        reader,
                        tick,
                        row,
                        &mut run.work,
                    )?)
                }
                WindowInputState::Fold(fold) => {
                    Some(fold.advance(&scan, operator, reader, tick, row, &mut run.work)?)
                }
                WindowInputState::HeaderWindow(fold) => Some(fold.advance(
                    &scan,
                    operator,
                    reader,
                    tick,
                    range_clock,
                    true,
                    row,
                    &mut run.work,
                )?),
                WindowInputState::Anchored(anchored) => Some(anchored.advance(
                    &scan,
                    operator,
                    reader,
                    tick,
                    range_clock,
                    row,
                    &mut run.work,
                )?),
                WindowInputState::Special(special) => Some(special.advance(
                    &scan,
                    operator,
                    reader,
                    tick,
                    range_clock,
                    row,
                    &mut run.work,
                )?),
                WindowInputState::Rate(rate) => Some(rate.advance(
                    &scan,
                    operator,
                    reader,
                    tick,
                    range_clock,
                    row,
                    &mut run.work,
                )?),
                WindowInputState::Instant(tail) => Some(scan.advance_instant_tail(
                    tail,
                    operator,
                    reader,
                    tick,
                    row,
                    &mut run.work,
                )?),
                WindowInputState::Read(decoder) => {
                    let forward = if fixed.is_none()
                        && !self.statistics_only
                        && self.schedule.width > 0
                        && self.schedule.step_ms >= self.schedule.width
                    {
                        scan.advance_disjoint_window(
                            operator,
                            reader,
                            tick,
                            range_clock,
                            row,
                            &mut run.work,
                        )?
                    } else {
                        None
                    };
                    if forward.is_none() {
                        scan.advance_tick(reader, tick, decoder, true, row)?;
                    }
                    forward
                }
            };
            let final_tick = fixed.is_none() && tick == scan.ticks.end_ms;
            let released = reader.scanned_to().and_then(|scanned| {
                if final_tick {
                    Some(scanned)
                } else if per_tick {
                    // Later ticks read the same matrix again; the last tick closes the reader.
                    None
                } else {
                    tick.checked_add(self.schedule.step_ms)
                        .map(|next| (next - self.schedule.width).min(scanned))
                }
            });
            let (mut result, units, release_from) = match forward {
                Some(result) => result,
                None => scan.evaluate_tick(
                    member.input.operator,
                    reader,
                    tick,
                    range_clock,
                    released,
                    row,
                    run.control,
                    run.account,
                    &mut run.work,
                )?,
            };
            run.window_notes(&result.annotations, name)?;
            let before = run.progress.units();
            let produced = run.value_reaching(
                ordinal,
                publish_time,
                result.value.as_ref().map(OwnedValue::as_ref),
                units,
                name,
                member.state,
                |_| Ok(Bytes::Borrowed(name)),
            );
            crate::base::statistics::add_units(
                &mut member.logical,
                run.progress.units().saturating_sub(before),
                run.account,
            );
            let (produced, at) = produced?;
            reached = reached.max(at);
            if let Some(value) = produced
                && !discard_pending
            {
                let value = match value {
                    crate::eval::series::selector::SelectorValue::Owned(parts) => parts,
                    crate::eval::series::selector::SelectorValue::Borrowed(_)
                        if run.map_effects.is_empty() =>
                    {
                        ValueParts {
                            value: result.value.take().expect("pending window value"),
                            float_samples: result.float_samples.take(),
                        }
                    }
                    crate::eval::series::selector::SelectorValue::Borrowed(value) => {
                        let value = OwnedValue::from_sample_with(
                            value,
                            run.account,
                            MemoryKind::Workspace,
                            crate::histogram::work::HistogramWork::streaming(row),
                        )?;
                        let float_samples =
                            crate::base::statistics::hold_float(run.account, value.as_ref());
                        ValueParts {
                            value,
                            float_samples,
                        }
                    }
                };
                debug_assert!(output.is_none());
                output = Some(value);
            }
            member.examined(
                ordinal,
                match fixed {
                    // The next request tick calls the function again, also before the @ time.
                    Some(_) if per_tick => time,
                    Some(_) => time.max(tick),
                    None => tick,
                },
                discard_pending,
                run,
            )?;
            if let Some(released) = released
                && reader.keep_from().is_some_and(|first| first <= released)
            {
                if final_tick {
                    reader.release_inclusive_row(released, row)?;
                } else {
                    reader.release(release_from.unwrap_or(released.saturating_add(1)), row)?;
                }
            }
        }
        Ok((output, reached))
    }

    fn arbitrate_group_failure<I: MemberInput, S: SeriesSource>(
        &self,
        error: ExecutionError,
        ordinal: usize,
        members: &mut [Member<'_, I>],
        readers: &mut [SeriesReader<S>],
        membership: &Memberships<'_>,
        ordinals: Option<&[usize]>,
        run: &mut FoldRun<'_>,
    ) -> ExecutionError {
        // A fixed member is read once, unless its function runs at every step.
        let once = self.fixed.is_some_and(|fixed| !fixed.per_tick);
        let (winner, error) = first_member_failure(error, ordinal, |earlier| {
            while members[earlier]
                .through
                .is_none_or(|time| time < self.last && !once)
            {
                let tick = match members[earlier].through {
                    None => Ok(self.first),
                    Some(previous) => previous
                        .checked_add(self.schedule.step_ms)
                        .filter(|tick| *tick <= self.last)
                        .ok_or(StorageError::Invalid("invalid group drain schedule")),
                };
                let tick = tick?;
                let mut drain_row = Row::new(run.control, run.account);
                let result = drain_row.begin().and_then(|()| {
                    let source = ordinals.map_or(earlier, |ordinals| ordinals[earlier]);
                    self.advance_group_member(
                        source,
                        &mut members[earlier],
                        membership.at(earlier).name,
                        &mut readers[earlier],
                        tick,
                        tick - self.source_shift_ms(),
                        true,
                        &mut drain_row,
                        run,
                    )
                });
                readers[earlier].sync_resources();
                drain_row.end();
                result?;
            }
            Ok(())
        });
        if !group_error_bypasses_arbiter(&error) {
            let mut logical = 0;
            for member in &members[..=winner] {
                crate::base::statistics::add_units(&mut logical, member.logical, run.account);
            }
            // A per-tick member already credited every tick it evaluated.
            if let Some(fixed) = self.fixed.filter(|fixed| !fixed.per_tick) {
                logical =
                    crate::base::statistics::repeated_units(logical, fixed.copies, run.account);
            }
            run.progress.fail(logical);
        }
        error
    }

    fn append_computed_group_member(
        root: NodeId,
        child: &GroupDescriptor,
        descriptors: &mut AccountedVec<GroupDescriptor>,
        membership: &mut AccountedVec<Membership<AccountedVec<u8>>>,
        positions: &mut crate::support::position_index::PositionIndex,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let Expr::Aggregate {
            grouping, without, ..
        } = &run.compiled.expression.arena[root].expression
        else {
            unreachable!("computed aggregate")
        };
        run.control.check()?;
        let hash = crate::plan::descriptors::group_hash(
            &child.labels,
            grouping.as_deref(),
            *without,
            run.control,
            run.account,
        )?;
        let labels = crate::plan::descriptors::copy_group_key(
            &child.labels,
            grouping.as_deref(),
            *without,
            run.control,
            run.account,
        )?;
        let group = positions.find(
            hash,
            |position| {
                let descriptor = &descriptors[position];
                if descriptor.hash != hash {
                    return Ok(false);
                }
                same_group_key(
                    &descriptor.labels,
                    raw_labels(&labels),
                    run.control,
                    run.account,
                )
            },
            run.control,
            run.account,
        )?;
        let group = if let Some(group) = group {
            group
        } else {
            let group = descriptors.len();
            descriptors.push(GroupDescriptor { hash, labels });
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
        crate::model::result::append_bytes_checked(&mut owned, name, run.account, run.control)?;
        membership.push(Membership { group, name: owned });
        Ok(())
    }

    pub(super) fn prepare_computed_group_members(
        &self,
        root: NodeId,
        children: &[GroupDescriptor],
        run: &mut FoldRun<'_>,
    ) -> Result<(AccountedVec<GroupDescriptor>, Memberships<'static>), ExecutionError> {
        let workspace = AllocationContext::new(run.account, MemoryKind::Workspace);
        let mut descriptors =
            AccountedVec::<GroupDescriptor>::new(run.account, MemoryKind::Workspace);
        let mut membership = AccountedVec::with_capacity_in(children.len(), Some(&workspace));
        let mut positions = crate::support::position_index::PositionIndex::new(run.account);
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
        Ok((descriptors, Memberships::Owned(membership)))
    }

    pub(super) fn prepare_selector_members<'a, 'q, Q: QueryProvider + 'q>(
        &self,
        roster: &'a [crate::plan::catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
    ) -> Result<(AccountedVec<Member<'a, RawSelector>>, Memberships<'a>), ExecutionError> {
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
                name,
            });
        }
        Ok((members, Memberships::Borrowed(membership)))
    }

    pub(super) fn prepare_window_members<'a, 'q, Q: QueryProvider + 'q>(
        &self,
        roster: &'a [crate::plan::catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        operator: WindowOperator,
    ) -> Result<(AccountedVec<Member<'a, WindowInput>>, Memberships<'a>), ExecutionError> {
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
                name,
            });
        }
        Ok((members, Memberships::Borrowed(membership)))
    }

    pub(super) fn prepare_group_members<'a, 'q, I: MemberInput, Q: QueryProvider + 'q>(
        &self,
        root: NodeId,
        roster: &'a [crate::plan::catalog::OwnedSeries<'q, Q>],
        run: &mut FoldRun<'_>,
        config: I::Config,
    ) -> Result<
        (
            AccountedVec<GroupDescriptor>,
            AccountedVec<Member<'a, I>>,
            Memberships<'a>,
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
        let mut positions = crate::support::position_index::PositionIndex::new(account);
        let mut projected = AccountedVec::<LabelRef<'_>>::new(account, MemoryKind::Workspace);
        // The range function marks every member. Go forms its groups before removing those labels.
        let input_labels =
            if self.delays_window_group_labels(run.compiled.options.delayed_name_removal) {
                LabelProjection::All
            } else {
                self.projection
            };
        for row in roster {
            control.check()?;
            let series = &row.value;
            let (name, labels) = projected_labels(series, input_labels, control, account)?;
            let hash = group_hash_refs(&labels, grouping.as_deref(), *without, control, account)?;
            projected.clear();
            for label in &*labels {
                if crate::model::label_sets::keep_name(
                    label.name,
                    grouping.as_deref(),
                    *without,
                    control,
                    account,
                )? {
                    projected.push(*label);
                }
            }
            let group = if let Some(group) = positions.find(
                hash,
                |position| {
                    let prior = &descriptors[position];
                    if prior.hash != hash {
                        return Ok(false);
                    }
                    same_group_key(&prior.labels, projected.iter().copied(), control, account)
                },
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
            membership.push(Membership { group, name });
        }
        Ok((descriptors, members, Memberships::Borrowed(membership)))
    }
}

#[cfg(test)]
mod layout_tests {
    use super::*;

    #[test]
    #[cfg(target_pointer_width = "64")]
    fn window_member_state_holds_only_a_borrowed_label() {
        assert_eq!(
            std::mem::size_of::<<RawSelector as MemberInput>::State<'static>>(),
            0
        );
        assert!(std::mem::size_of::<WindowInput>() < 176);
        assert_eq!(
            std::mem::size_of::<<WindowInput as MemberInput>::State<'static>>(),
            std::mem::size_of::<Option<&[u8]>>()
        );
        assert_eq!(std::mem::size_of::<Membership<&[u8]>>(), 24);
        assert_eq!(std::mem::size_of::<RawSelector>(), 80);
        assert_eq!(std::mem::size_of::<ProjectedSeed<ValueParts>>(), 72);
        assert_eq!(
            std::mem::size_of::<Option<ProjectedSeed<ValueParts>>>(),
            std::mem::size_of::<ProjectedSeed<ValueParts>>()
        );
        assert_eq!(
            std::mem::size_of::<crate::eval::instant_select::ResumePoint<ValueParts>>(),
            56
        );
        assert_eq!(std::mem::size_of::<Member<'static, RawSelector>>(), 104);
        assert!(std::mem::size_of::<Member<'static, WindowInput>>() < 320);
    }
}
