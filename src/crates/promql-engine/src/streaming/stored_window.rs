// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window and publish its result on the query clock.
use super::*;

#[path = "stored_members.rs"]
mod stored_members;
use crate::{
    range_extended::ForwardRange,
    range_float::{RateKind, RateWindow},
    range_step::{Kernel, Output},
    statistics::{ValueParts, add_units, repeated_units, weight},
    streaming::selector::{SelectorPoint, SelectorValue},
    streaming::{MatrixInterval, MatrixStream, Read, SeriesSource, open_matrix},
};

#[derive(Clone, Copy, PartialEq)]
pub(super) struct StoredWindow {
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) output: Grid,
    pub(super) invariant: bool,
    pub(super) request_maps: usize,
    pub(super) value_time_ms: i64,
    pub(super) source_end_ms: i64,
    pub(super) matrix: MatrixInterval,
    pub(super) extended_rate: Option<(RateKind, bool)>,
}

pub(super) fn matrix_interval(
    end: i64,
    range_ns: i64,
    lookback_ns: i64,
    smoothed: bool,
) -> Option<MatrixInterval> {
    let lower = end.checked_sub(range_ns.checked_add(lookback_ns)? / 1_000_000)?;
    if !smoothed {
        return Some(MatrixInterval::new(lower, end));
    }
    let end_ms = end.checked_add(lookback_ns / 1_000_000)?;
    // The pinned iterator rounds the doubled duration after multiplication only for its seek.
    let buffer_ms = (range_ns / 1_000_000).checked_add(lookback_ns.checked_mul(2)? / 1_000_000)?;
    Some(MatrixInterval {
        lower_ms: lower,
        end_ms,
        seek_ms: end_ms.checked_sub(buffer_ms)?,
    })
}

fn at_time(
    mut window: StoredWindow,
    operands: &mut RangeOperands,
    control: &Control,
    account: &QueryAccounting,
) -> Result<StoredWindow, ExecutionError> {
    for (slot, operand) in operands {
        window.parameters[*slot] = operand.evaluate(window.value_time_ms, control, account)?;
    }
    Ok(window)
}

impl StoredWindow {
    pub(super) fn labels(self) -> LabelProjection {
        if matches!(self.function, RangeFunction::Fold(kind) if kind.preserves_name()) {
            LabelProjection::All
        } else {
            LabelProjection::DropReserved
        }
    }
}

impl Plan {
    #[allow(clippy::too_many_arguments)]
    pub(super) fn run_stored_window<Q: QueryProvider, S: OutputSink>(
        &self,
        window: StoredWindow,
        compiled: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        labels: SeriesLabels<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        let _inner = account.phase(crate::statistics::Phase::Inner);
        let physical = self
            .schedule
            .rate_window(window.source_end_ms, compiled.options.start_timestamps);
        let mut tick =
            ProductiveTick::new(None, false, compiled.options.delayed_name_removal, account);
        let mut missing = self.root.absence().map(|arg| {
            Absence::new(
                arg,
                window.output,
                window.invariant || window.output.start_ms == window.output.end_ms,
                account,
            )
        });
        let progress = PrimaryProgress::new(account, 0, !window.invariant);
        let mut range_operands = self.range_operands(compiled, scope.prepared, control, account)?;
        let (request_maps, child_maps) = self.maps.split_at(window.request_maps);
        let mut run = FoldRun {
            plan: self,
            compiled,
            scope,
            progress: &progress,
            notes,
            control,
            account,
            work: WindowWork::default(),
            rank_bits: AccountedVec::new(account, MemoryKind::Workspace),
            map_effects: MapEffects::new_request(
                child_maps,
                compiled,
                scope.prepared,
                window.output,
                control,
                account,
            )?,
        };
        let changing = !window.invariant
            && window.output.start_ms + window.output.interval_ms <= window.output.end_ms;
        if changing {
            run.run_changing_stored(
                window,
                physical,
                catalog,
                labels,
                &mut range_operands,
                &mut missing,
                sink,
            )?;
            return run.map_effects.finish(run.notes);
        }
        let mut source_row = crate::streaming::Row::new(control, account);
        source_row.begin()?;
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            catalog
                .with_series(
                    self.selector,
                    ordinal,
                    |series| -> Result<(), ExecutionError> {
                        let mut consume = |effects: &mut MapEffects<'_>, time_ms, value| {
                            let point = SelectorPoint {
                                time_ms,
                                start_time_ms: 0,
                                value: SelectorValue::Owned(value),
                            };
                            let Some(value) = effects.apply(point, time_ms, ordinal, |vector| {
                                labels.metric_at(series, vector, control, account)
                            })?
                            else {
                                return Ok(());
                            };
                            if let Some(missing) = &mut missing {
                                missing.present(time_ms, control, account)?;
                            } else {
                                tick.stage(ordinal, value, request_maps, control, account)?;
                            }
                            Ok::<(), ExecutionError>(())
                        };
                        if let Some(value) = run.stored_value(
                            window,
                            physical,
                            series,
                            catalog.query(),
                            &mut range_operands,
                            &mut source_row,
                        )? {
                            consume(&mut run.map_effects, window.value_time_ms, value)?;
                        }
                        Ok(())
                    },
                )
                .expect("expanded range-function roster")?;
        }
        if window.invariant {
            let copies = window
                .output
                .steps()
                .expect("prepared invariant output grid");
            account.queryable_samples(repeated_units(progress.units(), copies, account));
            source_row.samples_read(progress.units());
        }
        source_row.end();
        run.map_effects.finish(run.notes)?;
        if let Some(missing) = missing {
            return missing.publish(
                compiled,
                matches!(self.root, SeriesRoot::AbsentOverTime(_))
                    && compiled.options.delayed_name_removal,
                sink,
                control,
                account,
            );
        }
        tick.publish(
            catalog,
            self.selector,
            labels,
            window.output,
            scope.prepared,
            sink,
            control,
            account,
            request_maps,
            compiled,
            notes,
        )
    }
}

impl FoldRun<'_> {
    fn stored_value(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        query: &impl QueryProvider,
        range_operands: &mut RangeOperands,
        row: &mut crate::streaming::Row,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let bounds = self.scope.data_bounds;
        let Some(reader) = open_matrix(series, bounds, window.matrix, self.control, self.account)?
        else {
            return Ok(None);
        };
        self.evaluate_stored(window, physical, series, query, range_operands, reader, row)
    }

    fn evaluate_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        query: &impl QueryProvider,
        range_operands: &mut RangeOperands,
        reader: MatrixStream<impl SeriesSource>,
        row: &mut crate::streaming::Row,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        let window = at_time(window, range_operands, control, account)?;
        let mut reader = reader.with_statistics(self.plan.statistics_only);
        let (result, units) =
            self.reduce_stored(window, physical, query, &mut reader, Read::Forward, row)?;
        reader.release(row)?;
        self.stored_output(window, series, result, units)
    }

    fn reduce_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        query: &impl QueryProvider,
        reader: &mut MatrixStream<impl SeriesSource>,
        read: Read,
        row: &mut crate::streaming::Row,
    ) -> Result<(Output, u64), ExecutionError> {
        let (control, account) = (self.control, self.account);
        let arithmetic = crate::streaming::Row::new(control, account);
        let outcome = (|| -> Result<(Output, u64), ExecutionError> {
            enum Reducer {
                Window(Kernel),
                Extended(ForwardRange),
            }
            let mut reducer = match window.extended_rate {
                Some((kind, smoothed)) => {
                    Reducer::Extended(ForwardRange::new(physical.into(), kind, smoothed, account))
                }
                None => Reducer::Window(Kernel::new(
                    window.function,
                    window.parameters,
                    window.value_time_ms,
                    physical.into(),
                    account,
                )),
            };
            let mut units = 0;
            let mut kernel_error = None;
            // The matrix iterator finishes this member before its function can fail.
            reader.visit_members(read, row, |_, sample| {
                add_units(&mut units, weight(sample.value), account);
                if kernel_error.is_none() {
                    match &mut reducer {
                        Reducer::Extended(rate) => rate.receive(sample),
                        Reducer::Window(Kernel::Fold(step))
                            if sample.time_ms <= physical.start_ms =>
                        {
                            kernel_error = step
                                .replace_transition_anchor_with(
                                    sample,
                                    crate::histogram_work::HistogramWork::streaming(&arithmetic),
                                )
                                .err()
                                .map(Into::into);
                        }
                        Reducer::Window(kernel) => {
                            kernel_error = kernel
                                .receive_with(
                                    sample,
                                    crate::histogram_work::HistogramWork::streaming(&arithmetic),
                                )
                                .err()
                        }
                    }
                }
                Ok(())
            })?;
            if read == Read::Forward && !window.invariant {
                row.samples_read(units);
            }
            if let Some(error) = kernel_error {
                return Err(error.into());
            }
            if units == 0 {
                return Ok((Output::default(), 0));
            }
            self.scope.prepared.sample_statistics_time(
                self.plan.fold,
                window.value_time_ms,
                control,
                account,
            )?;
            let result = match reducer {
                Reducer::Extended(rate) => rate
                    .finish_with(&arithmetic, |consume| {
                        reader.visit_members(Read::Replay, row, |index, sample| {
                            Ok(consume(index, sample)?)
                        })
                    })?
                    .into(),
                Reducer::Window(mut kernel) => numeric::finish_window(
                    &mut kernel,
                    query,
                    control,
                    account,
                    &mut self.work,
                    &mut self.rank_bits,
                    &arithmetic,
                    |consume| {
                        reader.visit(Read::Replay, row, |sample| {
                            consume(numeric::at_tick(sample, window.matrix.end_ms))
                        })
                    },
                )?,
            };
            Ok((result, units))
        })();
        row.absorb(&arithmetic);
        outcome
    }

    fn stored_output(
        &mut self,
        window: StoredWindow,
        series: &impl Series,
        mut result: Output,
        units: u64,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        if units == 0 {
            return Ok(None);
        }
        self.progress.add(units);
        if result.invalid_quantile
            || result.annotations.iter().any(Option::is_some)
            || matches!(window.function, RangeFunction::Rate(kind) if kind.checks_counter_name())
        {
            let name = projected_labels(series, LabelProjection::All, control, account)?.0;
            result.check_counter_name(window.function, name);
            self.annotations(&result, Some(window.parameters[0]), name)?;
        }
        if let Some(value) = result.value {
            if window.labels() != LabelProjection::All {
                let first = (series.label_count() != 0).then(|| series.label(0).name);
                crate::evaluator::check_reserved_name(first, account, control)?;
            }
            return Ok(Some(ValueParts {
                value,
                float_samples: result.float_samples,
            }));
        }
        Ok(None)
    }
}
