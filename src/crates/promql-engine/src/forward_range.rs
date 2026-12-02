// SPDX-License-Identifier: GPL-3.0-or-later
//! Direct float range queries on the native provider. Acquire each position once in series order.
use super::*;
use crate::{
    annotations::AnnotationKind,
    evaluator::metadata,
    frontend::ast::MatchType,
    numerical::{source_add, source_mul, source_sub},
    query_scopes::Grid,
    range_float::{Extrapolation, Point as FloatPoint, RateKind, RateWindow, extrapolation_factor},
    range_reduce::{FoldKind, NumericalFold},
    statistics::PrimaryProgress,
    storage::{CursorAction, Interrupted, WalkStart},
    value::SampleValueRef,
};

#[derive(Clone, Copy, PartialEq, Eq)]
enum Operator {
    Selector,
    Last,
    Rate,
    Instant {
        counter: bool,
        start_timestamps: bool,
    },
    Numeric(FoldKind),
    Extremum(FoldKind),
    Count,
    Present,
    #[cfg(feature = "qualification")]
    Median,
}

impl Operator {
    fn keeps_label(self, name: &[u8]) -> bool {
        matches!(self, Self::Selector | Self::Last) || !metadata(name)
    }
}

#[derive(Clone, Copy)]
struct Plan {
    operator: Operator,
    selector: NodeId,
    argument: NodeId,
    grid: Grid,
    width: i64,
    max_windows: usize,
    span: crate::storage::SelectorSpan,
    range_ns: i64,
}

impl Plan {
    // A window (end - width, end] is allocated only after its first present sample.
    fn open_for_sample(
        self,
        time: i64,
        next: &mut i64,
        last: i64,
        control: &Control,
        mut open: impl FnMut(i64),
    ) -> Result<(), Interrupted> {
        while *next <= last && *next - self.width < time {
            control.check()?;
            if time <= *next {
                open(*next);
            }
            *next += self.grid.interval_ms;
        }
        Ok(())
    }
}

impl CompiledQuery {
    fn forward_plan(&self, root: NodeId, prepared: &Prepared) -> Option<Plan> {
        let grid = Grid::from(prepared.evaluator_header());
        let header = prepared.header;
        if header.value_type != ValueType::Matrix
            || !grid.forward_without_wrap()
            || grid.start_ms != header.start_ms
            || grid.end_ms != header.end_ms
            || grid.interval_ms != header.step_ms
            || grid.end_ms.checked_sub(grid.start_ms)? < 0
        {
            return None;
        }
        let arena = &self.expression.arena;
        let (operator, selector, argument, range_ns, width) = match &arena[root].expression {
            Expr::Selector(_) => (
                Operator::Selector,
                root,
                root,
                0,
                prepared.lookback_ms(self.options.lookback_ms),
            ),
            Expr::Call {
                function: Some(f),
                arguments,
            } => {
                let operator = match f.name {
                    "rate" => Operator::Rate,
                    "irate" | "idelta" => Operator::Instant {
                        counter: f.name == "irate",
                        start_timestamps: self.options.start_timestamps,
                    },
                    "avg_over_time" => Operator::Numeric(FoldKind::Avg),
                    "sum_over_time" => Operator::Numeric(FoldKind::Sum),
                    "stdvar_over_time" => Operator::Numeric(FoldKind::Stdvar),
                    "stddev_over_time" => Operator::Numeric(FoldKind::Stddev),
                    "min_over_time" => Operator::Extremum(FoldKind::Min),
                    "max_over_time" => Operator::Extremum(FoldKind::Max),
                    "last_over_time" => Operator::Last,
                    "count_over_time" => Operator::Count,
                    "present_over_time" => Operator::Present,
                    #[cfg(feature = "qualification")]
                    "quantile_over_time"
                        if arguments.len() == 2
                            && matches!(
                                arena[arguments[0]].expression,
                                Expr::Number {
                                    value: 0.5,
                                    duration: false
                                }
                            ) =>
                    {
                        Operator::Median
                    }
                    _ => return None,
                };
                let arg = *arguments.last()?;
                let Expr::Matrix {
                    selector,
                    range,
                    range_expression: None,
                } = arena[arg].expression
                else {
                    return None;
                };
                (operator, selector, arg, range, range / 1_000_000)
            }
            _ => return None,
        };
        let Expr::Selector(s) = &arena[selector].expression else {
            return None;
        };
        let m = &s.modifiers;
        if width <= 0
            || s.anchored
            || s.smoothed
            || m.original_offset != 0
            || m.original_offset_expression.is_some()
            || m.timestamp.is_some()
            || m.start_or_end.is_some()
            || !s.matchers.iter().flatten().any(|m| {
                m.kind == MatchType::Equal && &*m.name == b"__name__" && !m.value.is_empty()
            })
        {
            return None;
        }
        grid.start_ms.checked_sub(width)?;
        Some(Plan {
            operator,
            selector,
            argument,
            grid,
            width,
            max_windows: usize::try_from((width - 1) / grid.interval_ms + 1).unwrap_or(usize::MAX),
            span: Default::default(),
            range_ns,
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn try_forward_range<Q: QueryProvider, S: OutputSink>(
        &self,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        root: NodeId,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<bool, ExecutionError> {
        let Some(plan) = self.forward_plan(root, scope.prepared) else {
            return Ok(false);
        };
        #[cfg(feature = "qualification")]
        if plan.operator == Operator::Median
            && (!catalog.query().has_retained_gauge() || plan.grid.interval_ms > plan.width)
        {
            return Ok(false);
        }
        if !catalog
            .query()
            .set_forward_range(plan.grid.start_ms, plan.grid.interval_ms, plan.width)
        {
            return Ok(false);
        }
        let mut notes = match catalog.expand(plan.selector, control, account) {
            Ok(notes) => notes,
            Err(failure) => {
                *annotations = failure.annotations.finish();
                return Err(failure.error.into());
            }
        };
        let rows = catalog.len(plan.selector);
        // A repeated output key needs the generic evaluator's timeline and error-order rules.
        let mut keys = AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..rows {
            let key = catalog
                .with_series(plan.selector, index, |series| {
                    crate::label_hash::grouping_filtered(
                        (0..series.label_count()).map(|i| series.label(i)),
                        control,
                        account,
                        |label| Ok(plan.operator.keeps_label(label.name)),
                    )
                })
                .expect("expanded native series")?;
            keys.push(key);
        }
        crate::evaluator_order::sort(&mut keys, control, account, u64::cmp)?;
        if keys.windows(2).any(|pair| pair[0] == pair[1]) {
            // Native selection returns no diagnostics. The generic path reuses the expanded roster.
            catalog.query().set_forward_range(0, 0, 0);
            return Ok(false);
        }
        drop(keys);

        let last = plan.grid.start_ms
            + (plan.grid.end_ms - plan.grid.start_ms) / plan.grid.interval_ms
                * plan.grid.interval_ms;
        let bounds = TimeBounds {
            start_ms: (plan.grid.start_ms - plan.width + 1).max(scope.data_bounds.start_ms),
            end_ms: last.min(scope.data_bounds.end_ms),
        };
        let progress = PrimaryProgress::new(account, 0, true);
        let mut warned = false;
        let mut output = |index: usize,
                          name: &[u8],
                          labels: &[crate::storage::LabelRef<'_>],
                          time: i64,
                          value: Option<f64>,
                          units: u64|
         -> Result<(), ExecutionError> {
            progress.add(units);
            let Some(value) = value else { return Ok(()) };
            scope
                .prepared
                .sample_statistics_time(root, time, control, account)?;
            if plan.operator == Operator::Rate
                && !warned
                && !name.is_empty()
                && ![
                    &b"_total"[..],
                    &b"_sum"[..],
                    &b"_count"[..],
                    &b"_bucket"[..],
                ]
                .iter()
                .any(|s| name.ends_with(s))
            {
                notes.add(
                    AnnotationKind::PossibleNonCounter,
                    name,
                    self.expression.arena[plan.argument].span,
                    &self.expression.source,
                    control,
                    account,
                )?;
                warned = true;
            }
            let _output_sample = crate::statistics::OwnedSamples::new(account, 1);
            scheduled_output::emit_point(
                sink,
                index,
                labels,
                SampleRef {
                    time_ms: time,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(value),
                },
                control,
                account,
            )?;
            account.output(1);
            Ok(())
        };
        #[cfg(feature = "qualification")]
        if plan.operator == Operator::Median {
            let member = |series| crate::storage::NativeReadMember {
                series,
                start_ms: bounds.start_ms,
                end_ms: bounds.end_ms,
            };
            // A later decline must leave the generic evaluator an untouched output sink.
            let mut eligible = rows != 0;
            for index in 0..rows {
                eligible = catalog
                    .with_series(plan.selector, index, |s| {
                        catalog
                            .query()
                            .can_retain_gauge(&member(s.qualification_handle()), control)
                    })
                    .expect("expanded native series")?;
                if !eligible {
                    break;
                }
            }
            if !eligible {
                catalog.query().set_forward_range(0, 0, 0);
                return Ok(false);
            }
            let result = (0..rows).try_for_each(|index| {
                catalog
                    .with_series(plan.selector, index, |series| {
                        let (name, labels) =
                            output_labels(series, plan.operator, control, account)?;
                        let opened = catalog.query().with_retained_gauge(
                            &member(series.qualification_handle()),
                            control,
                            |reader| {
                                catalog.query().forward_range_work(0, 1, 0);
                                let mut tick = plan.grid.start_ms;
                                let mut unread_from = bounds.start_ms;
                                while tick <= last {
                                    control.check()?;
                                    let range = TimeBounds {
                                        start_ms: (tick - plan.width + 1).max(bounds.start_ms),
                                        end_ms: tick.min(bounds.end_ms),
                                    };
                                    let (value, units) = retained_median(
                                        reader,
                                        catalog.query(),
                                        range,
                                        unread_from,
                                        control,
                                        account,
                                    )?;
                                    unread_from = range.end_ms.saturating_add(1);
                                    output(index, name, &labels, tick, value, units)?;
                                    tick += plan.grid.interval_ms;
                                }
                                Ok::<_, ExecutionError>(())
                            },
                        )?;
                        if !opened {
                            return Err(StorageError::Invalid(
                                "retained gauge plan changed during execution",
                            )
                            .into());
                        }
                        Ok(())
                    })
                    .expect("expanded native series")
            });
            *annotations = notes.finish();
            return result.map(|()| true);
        }
        #[cfg(feature = "qualification")]
        if rows > 1 && catalog.query().has_forward_group() {
            let grouped = scan_group(plan, last, bounds, catalog, control, account, &mut output);
            match grouped {
                Ok(true) => {
                    *annotations = notes.finish();
                    return Ok(true);
                }
                Ok(false) => {}
                Err(error) => {
                    *annotations = notes.finish();
                    return Err(error);
                }
            }
        }
        let mut delivery_width = plan.width;
        for index in 0..rows {
            control.check()?;
            let result = catalog
                .with_series(
                    plan.selector,
                    index,
                    |series| -> Result<(), ExecutionError> {
                        let mut plan = plan;
                        if plan.operator == Operator::Selector {
                            plan.span = series.native_selector_span();
                            let width = plan.span.scan_width(plan.width);
                            if delivery_width != width {
                                catalog.query().set_forward_range(
                                    plan.grid.start_ms,
                                    plan.grid.interval_ms,
                                    width,
                                );
                                delivery_width = width;
                            }
                        }
                        let bounds = plan.span.read_bounds(bounds, plan.width);
                        let (name, labels) =
                            output_labels(series, plan.operator, control, account)?;
                        let mut emit =
                            |time, value, units| output(index, name, &labels, time, value, units);
                        if bounds.start_ms <= bounds.end_ms {
                            let mut work = WindowWork::default();
                            let result = scan_series(
                                plan, last, series, bounds, control, account, &mut work, &mut emit,
                            );
                            catalog.query().forward_range_work(
                                work.folds,
                                work.max_windows,
                                work.max_resets,
                            );
                            result?;
                        }
                        Ok(())
                    },
                )
                .expect("expanded native series");
            if let Err(error) = result {
                *annotations = notes.finish();
                return Err(error);
            }
        }
        *annotations = notes.finish();
        Ok(true)
    }
}

#[cfg(feature = "qualification")]
fn retained_median(
    reader: &mut dyn crate::storage::RetainedGauge,
    query: &impl QueryProvider,
    range: TimeBounds,
    unread_from: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(Option<f64>, u64), StorageError> {
    use crate::temporal_quantile::{Pass, Step};
    let mut step = Step::new(0.5, account);
    let mut membership = true;
    let mut units = 0;
    let mut distinct = 0;
    loop {
        reader.visit(range, control, &mut |sample| {
            if membership && !sample.value.is_stale() {
                units += 1;
                distinct += u64::from(sample.time_ms >= unread_from);
            }
            step.receive(sample, control, account)
        })?;
        if membership {
            account.samples_read(distinct);
            membership = false;
        }
        match step.finish_pass(control, account)? {
            Pass::Replay => {}
            Pass::Complete(result) => return Ok((result.value, units)),
            Pass::Backing(backing) => {
                let value = crate::temporary_float_bits::quantile(
                    query,
                    backing.count,
                    backing.plan,
                    control,
                    account,
                    |writer| {
                        reader.visit(range, control, &mut |sample| {
                            if let SampleValueRef::Float(value) = sample.value
                                && !sample.value.is_stale()
                            {
                                writer.push(value.to_bits())?;
                            }
                            Ok(())
                        })
                    },
                )?;
                return Ok((Some(value), units));
            }
        }
    }
}

fn output_labels<'a>(
    series: &'a impl Series,
    operator: Operator,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(&'a [u8], AccountedVec<crate::storage::LabelRef<'a>>), ExecutionError> {
    let mut labels = AccountedVec::new(account, MemoryKind::Workspace);
    let mut name = &[][..];
    for n in 0..series.label_count() {
        control.check()?;
        let label = series.label(n);
        if label.name == b"__name__" {
            name = label.value;
        }
        if operator.keeps_label(label.name) {
            labels.push(label);
        }
    }
    Ok((name, labels))
}

#[derive(Default)]
struct WindowWork {
    folds: u64,
    max_windows: u64,
    max_resets: u64,
}

enum Accumulator {
    First(f64),
    Numeric(NumericalFold),
}

struct Window {
    end: i64,
    first_time: i64,
    before: u64,
    accumulator: Accumulator,
}

struct Windows {
    active: AccountedVec<Window>,
    // Only drops between consecutive present samples within a still-open window are needed.
    resets: AccountedVec<(i64, f64)>,
    previous: Option<(i64, f64)>,
    seen: u64,
    next: i64,
}

impl Windows {
    fn finish_before(
        &mut self,
        time: i64,
        plan: Plan,
        control: &Control,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let expired = self.active.partition_point(|w| w.end < time);
        if expired == 0 {
            return Ok(());
        }
        for w in self.active.drain(..expired) {
            control.check()?;
            let count = self.seen - w.before;
            let value = match (plan.operator, w.accumulator) {
                (Operator::Numeric(kind), Accumulator::Numeric(fold)) => Some(fold.finish(kind)),
                (Operator::Rate, Accumulator::First(first_value)) => {
                    let (last_time, last_value) = self.previous.expect("occupied rate window");
                    let mut delta = source_sub(last_value, first_value);
                    let start = self.resets.partition_point(|(t, _)| *t <= w.first_time);
                    let mut stride = crate::storage::ControlStride::new(control);
                    for &(_, correction) in &self.resets[start..] {
                        stride.tick()?;
                        delta = source_add(delta, correction);
                    }
                    let window = RateWindow {
                        start_ms: w.end - plan.width,
                        end_ms: w.end,
                        range_ns: plan.range_ns,
                        start_timestamps: false,
                    };
                    extrapolation_factor(
                        window.into(),
                        RateKind::Rate,
                        Extrapolation {
                            first_time: w.first_time,
                            last_time,
                            first_start: 0,
                            count,
                            first_value,
                            result_value: delta,
                        },
                    )
                    .map(|factor| source_mul(delta, factor))
                }
                _ => unreachable!("window and operator must agree"),
            };
            emit(w.end, value, count)?;
        }
        let discard = self.active.first().map_or(self.resets.len(), |w| {
            self.resets.partition_point(|(t, _)| *t <= w.first_time)
        });
        self.resets.drain(..discard);
        Ok(())
    }
}

// A count needs only its end and initial stream position. An extremum also keeps one float.
struct OccupiedWindows<T> {
    active: AccountedVec<(i64, u64, T)>,
    seen: u64,
    next: i64,
}

impl<T: Copy> OccupiedWindows<T> {
    fn new(first: i64, account: &QueryAccounting) -> Self {
        Self {
            active: AccountedVec::new(account, MemoryKind::Workspace),
            seen: 0,
            next: first,
        }
    }
    fn open_for_sample(
        &mut self,
        time: i64,
        last: i64,
        plan: Plan,
        initial: T,
        control: &Control,
        work: &mut WindowWork,
    ) -> Result<(), Interrupted> {
        plan.open_for_sample(time, &mut self.next, last, control, |end| {
            self.active
                .push_with_capacity_hint((end, self.seen, initial), plan.max_windows);
        })?;
        work.max_windows = work.max_windows.max(self.active.len() as u64);
        self.seen += u64::from(!self.active.is_empty());
        Ok(())
    }
    fn tail_len(&self, limit: u64) -> u64 {
        self.active
            .first()
            .map_or(0, |(_, before, _)| (self.seen - before).min(limit))
    }
    fn finish_before(
        &mut self,
        time: i64,
        control: &Control,
        mut emit: impl FnMut(i64, T, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let expired = self.active.partition_point(|(end, _, _)| *end < time);
        for (end, before, value) in self.active.drain(..expired) {
            control.check()?;
            emit(end, value, self.seen - before)?;
        }
        Ok(())
    }
}

enum SelectorSchedule {
    Lookback {
        tick: i64,
        source: Option<(i64, i64)>,
        used: bool,
    },
    Range(OccupiedWindows<()>),
}

struct SelectorState {
    latest: f64,
    schedule: SelectorSchedule,
}
impl SelectorState {
    #[allow(clippy::too_many_arguments)]
    fn flush(
        &mut self,
        until: i64,
        last: i64,
        plan: Plan,
        control: &Control,
        account: &QueryAccounting,
        captures: &mut crate::statistics::OwnedSamples,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        match &mut self.schedule {
            SelectorSchedule::Lookback { tick, source, used } => {
                while *tick < until && *tick <= last {
                    control.check()?;
                    if source.is_some_and(|(t, age)| t > tick.saturating_sub(age)) {
                        if !*used {
                            account.samples_read(1);
                            *used = true;
                        }
                        emit(*tick, Some(self.latest), 1)?;
                    }
                    *tick += plan.grid.interval_ms;
                }
            }
            SelectorSchedule::Range(windows) => {
                // Before the next sample arrives, every occupied window ends with the same float.
                windows.finish_before(until, control, |end, (), count| {
                    emit(end, Some(self.latest), count)
                })?;
                captures.resize(u64::from(!windows.active.is_empty()));
            }
        }
        Ok(())
    }
}

enum SeriesState {
    Selector(SelectorState),
    Windows(Windows),
    Counts(OccupiedWindows<()>),
    Extrema(OccupiedWindows<f64>),
    Instant {
        windows: OccupiedWindows<()>,
        tail: [FloatPoint; 2],
        counter: bool,
        start_timestamps: bool,
    },
}
impl SeriesState {
    fn new(plan: Plan, account: &QueryAccounting) -> Self {
        if matches!(plan.operator, Operator::Selector | Operator::Last) {
            Self::Selector(SelectorState {
                latest: 0.0,
                schedule: if plan.operator == Operator::Last {
                    SelectorSchedule::Range(OccupiedWindows::new(plan.grid.start_ms, account))
                } else {
                    SelectorSchedule::Lookback {
                        tick: plan.grid.start_ms,
                        source: None,
                        used: false,
                    }
                },
            })
        } else if let Operator::Instant {
            counter,
            start_timestamps,
        } = plan.operator
        {
            Self::Instant {
                windows: OccupiedWindows::new(plan.grid.start_ms, account),
                tail: [FloatPoint::default(); 2],
                counter,
                start_timestamps,
            }
        } else if matches!(plan.operator, Operator::Count | Operator::Present) {
            Self::Counts(OccupiedWindows::new(plan.grid.start_ms, account))
        } else if matches!(plan.operator, Operator::Extremum(_)) {
            Self::Extrema(OccupiedWindows::new(plan.grid.start_ms, account))
        } else {
            Self::Windows(Windows {
                active: AccountedVec::new(account, MemoryKind::Workspace),
                resets: AccountedVec::new(account, MemoryKind::Workspace),
                previous: None,
                seen: 0,
                next: plan.grid.start_ms,
            })
        }
    }
    #[allow(clippy::too_many_arguments)]
    fn accept(
        &mut self,
        s: SampleRef<'_>,
        interval_ms: i64,
        plan: Plan,
        last: i64,
        control: &Control,
        account: &QueryAccounting,
        captures: &mut crate::statistics::OwnedSamples,
        work: &mut WindowWork,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.finish_before(s.time_ms, plan, last, control, account, captures, emit)?;
        if s.value.is_stale() && plan.operator != Operator::Selector {
            return Ok(());
        }
        let SampleValueRef::Float(value) = s.value else {
            return Err(StorageError::Invalid("non-float native series").into());
        };
        let windows = match self {
            Self::Selector(sel) => {
                let occupied = match &mut sel.schedule {
                    SelectorSchedule::Lookback { source, used, .. } => {
                        *source = (!s.value.is_stale())
                            .then_some((s.time_ms, plan.width.max(interval_ms)));
                        *used = false;
                        source.is_some()
                    }
                    SelectorSchedule::Range(windows) => {
                        windows.open_for_sample(s.time_ms, last, plan, (), control, work)?;
                        !windows.active.is_empty()
                    }
                };
                sel.latest = value;
                captures.resize(u64::from(occupied));
                return Ok(());
            }
            Self::Instant {
                windows,
                tail,
                start_timestamps,
                ..
            } => {
                windows.open_for_sample(s.time_ms, last, plan, (), control, work)?;
                if !windows.active.is_empty() {
                    tail[0] = tail[1];
                    tail[1] = FloatPoint::from_sample(s, value, *start_timestamps);
                }
                captures.resize(windows.tail_len(2));
                return Ok(());
            }
            Self::Counts(counts) => {
                counts.open_for_sample(s.time_ms, last, plan, (), control, work)?;
                return Ok(());
            }
            Self::Extrema(windows) => {
                let Operator::Extremum(kind) = plan.operator else {
                    unreachable!("extremum window")
                };
                let mut stride = crate::storage::ControlStride::new(control);
                for (_, _, current) in windows.active.iter_mut() {
                    stride.tick()?;
                    if kind.replaces_extremum(*current, value) {
                        *current = value;
                    }
                }
                let opened = windows.open_for_sample(s.time_ms, last, plan, value, control, work);
                captures.resize(windows.active.len() as u64);
                opened?;
                work.folds = work.folds.saturating_add(windows.active.len() as u64);
                return Ok(());
            }
            Self::Windows(windows) => windows,
        };
        plan.open_for_sample(s.time_ms, &mut windows.next, last, control, |end| {
            windows.active.push_with_capacity_hint(
                Window {
                    end,
                    first_time: s.time_ms,
                    before: windows.seen,
                    accumulator: match plan.operator {
                        Operator::Numeric(kind) => {
                            Accumulator::Numeric(NumericalFold::new(kind).expect("numeric fold"))
                        }
                        Operator::Rate => Accumulator::First(value),
                        _ => unreachable!("window operator"),
                    },
                },
                plan.max_windows,
            );
            work.max_windows = work.max_windows.max(windows.active.len() as u64);
        })?;
        if !windows.active.is_empty() {
            if plan.operator == Operator::Rate {
                if let Some((previous_time, previous_value)) = windows.previous
                    && value < previous_value
                    && previous_time >= windows.active[0].first_time
                {
                    windows.resets.push((s.time_ms, previous_value));
                    work.max_resets = work.max_resets.max(windows.resets.len() as u64);
                }
                windows.previous = Some((s.time_ms, value));
                captures.resize(1 + windows.resets.len() as u64 + windows.active.len() as u64);
            } else {
                work.folds = work.folds.saturating_add(windows.active.len() as u64);
                let mut stride = crate::storage::ControlStride::new(control);
                for window in windows.active.iter_mut() {
                    stride.tick()?;
                    let Accumulator::Numeric(fold) = &mut window.accumulator else {
                        unreachable!("numeric window")
                    };
                    fold.add(value);
                }
            }
            windows.seen += 1;
        }
        Ok(())
    }
    #[allow(clippy::too_many_arguments)]
    fn finish_before(
        &mut self,
        until: i64,
        plan: Plan,
        last: i64,
        control: &Control,
        account: &QueryAccounting,
        captures: &mut crate::statistics::OwnedSamples,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Selector(sel) => sel.flush(until, last, plan, control, account, captures, emit),
            Self::Windows(windows) => windows.finish_before(until, plan, control, emit),
            Self::Instant {
                windows,
                tail,
                counter,
                ..
            } => {
                // All windows ending before the next input share their last two present samples.
                windows.finish_before(until, control, |end, (), count| {
                    let value = if count >= 2 {
                        tail[0].instant_value(tail[1], *counter)
                    } else {
                        None
                    };
                    emit(end, value, count)
                })?;
                captures.resize(windows.tail_len(2));
                Ok(())
            }
            Self::Counts(counts) => counts.finish_before(until, control, |end, (), count| {
                let value = if plan.operator == Operator::Present {
                    1.0
                } else {
                    count as f64
                };
                emit(end, Some(value), count)
            }),
            Self::Extrema(windows) => windows.finish_before(until, control, |end, value, count| {
                emit(end, Some(value), count)?;
                captures.resize(captures.units() - 1);
                Ok(())
            }),
        }
    }
    fn report_reads(&self, account: &QueryAccounting) {
        match self {
            Self::Windows(windows) => account.samples_read(windows.seen),
            Self::Counts(counts)
            | Self::Instant {
                windows: counts, ..
            } => account.samples_read(counts.seen),
            Self::Extrema(windows) => account.samples_read(windows.seen),
            Self::Selector(sel) => {
                if let SelectorSchedule::Range(windows) = &sel.schedule {
                    account.samples_read(windows.seen);
                }
            }
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn scan_series<S: Series>(
    plan: Plan,
    last: i64,
    series: &S,
    bounds: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
    work: &mut WindowWork,
    emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    let mut state = SeriesState::new(plan, account);
    let mut captures = crate::statistics::OwnedSamples::new(account, 0);
    let walked = crate::storage::walk_scheduled_pages::<_, ExecutionError>(
        series,
        bounds,
        WalkStart::Next,
        control,
        account,
        |sample, interval_ms| {
            state.accept(
                sample,
                interval_ms,
                plan,
                last,
                control,
                account,
                &mut captures,
                work,
                emit,
            )?;
            Ok(CursorAction::Next)
        },
        None,
    );
    state.report_reads(account);
    let _ = walked?;
    state.finish_before(last + 1, plan, last, control, account, &mut captures, emit)
}

#[cfg(feature = "qualification")]
#[allow(clippy::too_many_arguments)]
fn scan_group<Q: QueryProvider>(
    plan: Plan,
    last: i64,
    bounds: TimeBounds,
    catalog: &Catalog<'_, Q>,
    control: &Control,
    account: &QueryAccounting,
    emit: &mut impl FnMut(
        usize,
        &[u8],
        &[crate::storage::LabelRef<'_>],
        i64,
        Option<f64>,
        u64,
    ) -> Result<(), ExecutionError>,
) -> Result<bool, ExecutionError> {
    use crate::storage::{ControlStride, NativeReadMember, validate_walk_sample};
    let rows = catalog.len(plan.selector);
    let workspace = crate::accounting::AllocationContext::new(account, MemoryKind::Workspace);
    let mut members = AccountedVec::with_capacity_in(rows, Some(&workspace));
    let mut states = AccountedVec::with_capacity_in(rows, Some(&workspace));
    let mut work = WindowWork::default();
    for index in 0..rows {
        control.check()?;
        let (handle, span) = catalog
            .with_series(plan.selector, index, |series| {
                (series.qualification_handle(), series.native_selector_span())
            })
            .expect("expanded native series");
        let delivery = if plan.operator == Operator::Selector {
            span.scan_width(plan.width)
        } else {
            plan.width
        };
        if handle.is_null() || plan.grid.interval_ms > delivery {
            return Ok(false);
        }
        let bounds = if plan.operator == Operator::Selector {
            span.read_bounds(bounds, plan.width)
        } else {
            bounds
        };
        if bounds.start_ms > bounds.end_ms {
            return Ok(false);
        }
        members.push(NativeReadMember {
            series: handle,
            start_ms: bounds.start_ms,
            end_ms: bounds.end_ms,
        });
        states.push((
            SeriesState::new(plan, account),
            crate::statistics::OwnedSamples::new(account, 0),
            bounds,
            None,
        ));
    }
    let walked = catalog
        .query()
        .walk_forward_group(&members, control, |index, page| {
            let (state, captures, bounds, previous) = &mut states[index];
            catalog
                .with_series(plan.selector, index, |series| {
                    let (name, labels) = output_labels(series, plan.operator, control, account)?;
                    let mut stride = ControlStride::new(control);
                    for slot in 0..page.len() {
                        let sample = page.sample(slot);
                        validate_walk_sample::<ExecutionError>(
                            sample,
                            *bounds,
                            bounds.start_ms,
                            None,
                            previous,
                            &mut stride,
                            account,
                        )?;
                        state.accept(
                            sample,
                            page.rollup_interval_ms(),
                            plan,
                            last,
                            control,
                            account,
                            captures,
                            &mut work,
                            &mut |t, v, n| emit(index, name, &labels, t, v, n),
                        )?;
                    }
                    Ok::<_, ExecutionError>(())
                })
                .expect("expanded native series")
        });
    for (state, _, _, _) in states.iter() {
        state.report_reads(account);
    }
    catalog
        .query()
        .forward_range_work(work.folds, work.max_windows, work.max_resets);
    if !walked? {
        return Ok(false);
    }
    for (index, (state, captures, _, _)) in states.iter_mut().enumerate() {
        catalog
            .with_series(plan.selector, index, |series| {
                let (name, labels) = output_labels(series, plan.operator, control, account)?;
                state.finish_before(
                    last + 1,
                    plan,
                    last,
                    control,
                    account,
                    captures,
                    &mut |t, v, n| emit(index, name, &labels, t, v, n),
                )
            })
            .expect("expanded native series")?;
    }
    Ok(true)
}

#[cfg(test)]
#[path = "forward_range_tests.rs"]
mod tests;
