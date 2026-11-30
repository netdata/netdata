// SPDX-License-Identifier: GPL-3.0-or-later
//! Direct float range queries on the native provider. Acquire each position once in series order.
use super::*;
use crate::{
    annotations::AnnotationKind,
    evaluator::metadata,
    frontend::ast::MatchType,
    numerical::{source_add, source_mul, source_sub},
    query_scopes::Grid,
    range_float::{Extrapolation, RateKind, RateWindow, extrapolation_factor},
    range_reduce::{FoldKind, NumericalFold},
    statistics::PrimaryProgress,
    storage::{CursorAction, WalkStart, walk},
    value::SampleValueRef,
};

#[derive(Clone, Copy, PartialEq, Eq)]
enum Operator {
    Selector,
    Rate,
    Average,
}

#[derive(Clone, Copy)]
struct Plan {
    operator: Operator,
    selector: NodeId,
    argument: NodeId,
    grid: Grid,
    width: i64,
    span: crate::storage::SelectorSpan,
    range_ns: i64,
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
                    "avg_over_time" => Operator::Average,
                    _ => return None,
                };
                let arg = *arguments.first()?;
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
        let keeps = |name: &[u8]| plan.operator == Operator::Selector || !metadata(name);
        // A repeated output key needs the generic evaluator's timeline and error-order rules.
        let mut keys = AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..rows {
            let key = catalog
                .with_series(plan.selector, index, |series| {
                    crate::label_hash::grouping_filtered(
                        (0..series.label_count()).map(|i| series.label(i)),
                        control,
                        account,
                        |label| Ok(keeps(label.name)),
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
                        let mut labels = AccountedVec::new(account, MemoryKind::Workspace);
                        let mut name = &[][..];
                        for n in 0..series.label_count() {
                            control.check()?;
                            let label = series.label(n);
                            if label.name == b"__name__" {
                                name = label.value;
                            }
                            if keeps(label.name) {
                                labels.push(label);
                            }
                        }
                        let mut emit = |time: i64,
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
                                &labels,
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

#[derive(Default)]
struct WindowWork {
    folds: u64,
    max_windows: u64,
    max_resets: u64,
}

enum Accumulator {
    First(f64),
    Average(NumericalFold),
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
            let value = match w.accumulator {
                Accumulator::Average(avg) => Some(avg.finish(FoldKind::Avg)),
                Accumulator::First(first_value) => {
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
    let mut captures = crate::statistics::OwnedSamples::new(account, 0);
    if plan.operator == Operator::Selector {
        let mut tick = plan.grid.start_ms;
        let mut latest: Option<(i64, i64, f64)> = None;
        let mut used = false;
        let mut flush = |until: i64,
                         latest: Option<(i64, i64, f64)>,
                         used: &mut bool|
         -> Result<(), ExecutionError> {
            while tick < until && tick <= last {
                control.check()?;
                if let Some((_, _, value)) =
                    latest.filter(|(t, age, _)| *t > tick.saturating_sub(*age))
                {
                    if !*used {
                        account.samples_read(1);
                        *used = true;
                    }
                    emit(tick, Some(value), 1)?;
                }
                tick += plan.grid.interval_ms;
            }
            Ok(())
        };
        let _ = crate::storage::walk_scheduled_pages::<_, ExecutionError>(
            series,
            bounds,
            WalkStart::Next,
            control,
            account,
            |s, interval_ms| {
                flush(s.time_ms, latest, &mut used)?;
                let SampleValueRef::Float(value) = s.value else {
                    return Err(StorageError::Invalid("non-float native series").into());
                };
                latest = (!s.value.is_stale()).then_some((
                    s.time_ms,
                    plan.width.max(interval_ms),
                    value,
                ));
                captures.resize(u64::from(latest.is_some()));
                used = false;
                Ok(CursorAction::Next)
            },
            None,
        )?;
        return flush(last + 1, latest, &mut used);
    }
    let mut windows = Windows {
        active: AccountedVec::new(account, MemoryKind::Workspace),
        resets: AccountedVec::new(account, MemoryKind::Workspace),
        previous: None,
        seen: 0,
        next: plan.grid.start_ms,
    };
    let walked =
        walk::<_, ExecutionError>(series, bounds, WalkStart::Next, control, account, |s| {
            windows.finish_before(s.time_ms, plan, control, emit)?;
            if s.value.is_stale() {
                return Ok(CursorAction::Next);
            }
            let SampleValueRef::Float(value) = s.value else {
                return Err(StorageError::Invalid("non-float native series").into());
            };
            // Empty steps need neither a window allocation nor an output record.
            while windows.next <= last && windows.next - plan.width < s.time_ms {
                control.check()?;
                if s.time_ms <= windows.next {
                    windows.active.push(Window {
                        end: windows.next,
                        first_time: s.time_ms,
                        before: windows.seen,
                        accumulator: if plan.operator == Operator::Average {
                            Accumulator::Average(
                                NumericalFold::new(FoldKind::Avg).expect("average fold"),
                            )
                        } else {
                            Accumulator::First(value)
                        },
                    });
                    work.max_windows = work.max_windows.max(windows.active.len() as u64);
                }
                windows.next += plan.grid.interval_ms;
            }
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
                        let Accumulator::Average(avg) = &mut window.accumulator else {
                            unreachable!("average window")
                        };
                        avg.add(value);
                    }
                }
                windows.seen += 1;
            }
            Ok(CursorAction::Next)
        });
    account.samples_read(windows.seen);
    let _ = walked?;
    windows.finish_before(last + 1, plan, control, emit)
}
