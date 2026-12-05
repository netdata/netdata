// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window and publish its result on the query clock.
use super::*;
use crate::{
    query_scopes::Traversal,
    range_extended::ForwardRange,
    range_float::{RateKind, RateWindow},
    range_step::{Kernel, Output},
    statistics::{ValueParts, add_units, repeated_units, weight},
    streaming::selector::{SelectorPoint, SelectorValue},
    streaming::{MatrixInterval, MatrixStream, Read, SeriesSource, open_matrix},
};
use std::cell::OnceCell;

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
        let mut missing = self
            .root
            .absence()
            .map(|arg| MissingTicks::new(arg, window.output, window.invariant, account));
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
        let mut productive = 0;
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            catalog
                .with_series(
                    self.selector,
                    ordinal,
                    |series| -> Result<(), ExecutionError> {
                        let rewritten = OnceCell::new();
                        let views = OnceCell::new();
                        let id = if compiled.options.delayed_name_removal {
                            productive
                        } else {
                            ordinal
                        };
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
                            } else if changing {
                                scheduled_output::emit_point(
                                    sink,
                                    id,
                                    labels.cached_views(
                                        series, &rewritten, &views, control, account,
                                    )?,
                                    SampleRef {
                                        time_ms,
                                        start_time_ms: 0,
                                        value: value.as_ref(),
                                    },
                                    control,
                                    account,
                                )?;
                                account.output(1);
                            } else {
                                tick.stage(ordinal, value, request_maps, control, account)?;
                            }
                            Ok(())
                        };
                        if let Some(value) = run.stored_value(
                            window,
                            physical,
                            series,
                            catalog.query(),
                            &mut range_operands,
                            changing.then_some(&mut consume),
                        )? {
                            consume(&mut run.map_effects, window.value_time_ms, value)?;
                        }
                        if let Some(missing) = &mut missing {
                            missing.finish_member(control, account)?;
                        }
                        productive += usize::from(views.get().is_some());
                        Ok(())
                    },
                )
                .expect("expanded range-function roster")?;
        }
        run.map_effects.finish(run.notes)?;
        if window.invariant {
            let copies = window
                .output
                .steps()
                .expect("prepared invariant output grid");
            account.queryable_samples(repeated_units(progress.units(), copies, account));
            account.samples_read(progress.units());
        }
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

type PredictionSink<'a> =
    &'a mut dyn FnMut(&mut MapEffects<'_>, i64, ValueParts) -> Result<(), ExecutionError>;

impl FoldRun<'_> {
    fn stored_value(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        query: &impl QueryProvider,
        range_operands: &mut RangeOperands,
        mut predictions: Option<PredictionSink<'_>>,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let bounds = self.scope.data_bounds;
        #[cfg(feature = "qualification")]
        if window.extended_rate.is_none()
            && query.has_retained_gauge()
            && (predictions.is_some()
                || matches!(
                    window.function,
                    RangeFunction::Numeric(
                        NumericRangeFunction::Mad | NumericRangeFunction::Quantile
                    )
                )
                || matches!(window.function, RangeFunction::Rate(kind) if kind.checks_counter_name()))
            && window.matrix.lower_ms.checked_add(1) == Some(bounds.start_ms)
            && window.matrix.end_ms == bounds.end_ms
        {
            // Retaining the window can serve repeat visits without acquiring its pages again.
            let member = crate::storage::NativeReadMember {
                series: series.qualification_handle(),
                start_ms: bounds.start_ms,
                end_ms: bounds.end_ms,
            };
            let mut value = None;
            if query.with_retained_gauge(&member, self.control, |native| {
                let source = crate::streaming::RetainedSource::new(native, bounds, physical.end_ms);
                let reader = crate::streaming::SeriesReader::new(source, bounds, self.account)?;
                value = self.evaluate_stored(
                    window,
                    physical,
                    series,
                    query,
                    range_operands,
                    MatrixStream::new(reader, window.matrix.lower_ms, window.matrix.end_ms),
                    predictions.take(),
                )?;
                Ok::<(), ExecutionError>(())
            })? {
                return Ok(value);
            }
        }
        let Some(reader) = open_matrix(series, bounds, window.matrix, self.control, self.account)?
        else {
            return Ok(None);
        };
        self.evaluate_stored(
            window,
            physical,
            series,
            query,
            range_operands,
            reader,
            predictions.take(),
        )
    }

    fn evaluate_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        query: &impl QueryProvider,
        range_operands: &mut RangeOperands,
        reader: MatrixStream<impl SeriesSource>,
        predictions: Option<PredictionSink<'_>>,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        let mut window = at_time(window, range_operands, control, account)?;
        let mut reader = reader.with_statistics(self.plan.statistics_only);
        let (mut result, units) =
            self.reduce_stored(window, physical, query, &mut reader, Read::Forward)?;
        let Some(emit) = predictions else {
            reader.release(control, account)?;
            return self.stored_output(window, series, result, units);
        };
        if result.value.is_none() {
            reader.release(control, account)?;
            // Fewer than two floats cannot produce a fit on any request tick.
            let steps = window.output.steps().expect("prepared prediction grid");
            self.stored_output(
                window,
                series,
                result,
                repeated_units(units, steps, account),
            )?;
            return Ok(None);
        }
        let mut clock = Traversal::new(window.output, true);
        loop {
            let time = window.value_time_ms;
            clock.advance();
            let Some((next, _)) = clock.current() else {
                reader.release(control, account)?;
                let value = self
                    .stored_output(window, series, result, units)?
                    .expect("productive fit");
                emit(&mut self.map_effects, time, value)?;
                return Ok(None);
            };
            let value = self
                .stored_output(window, series, result, units)?
                .expect("productive fit");
            emit(&mut self.map_effects, time, value)?;
            // The request time changes the rounded terms of the regression, even for a fixed matrix.
            window.value_time_ms = next;
            window = at_time(window, range_operands, control, account)?;
            let (replayed, observed) =
                self.reduce_stored(window, physical, query, &mut reader, Read::Replay)?;
            if observed != units || replayed.value.is_none() {
                return Err(
                    StorageError::Invalid("provider replay changed prediction window").into(),
                );
            }
            result = replayed;
        }
    }

    fn reduce_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        query: &impl QueryProvider,
        reader: &mut MatrixStream<impl SeriesSource>,
        read: Read,
    ) -> Result<(Output, u64), ExecutionError> {
        let (control, account) = (self.control, self.account);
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
        reader.visit_members(read, control, account, |_, sample| {
            add_units(&mut units, weight(sample.value), account);
            if kernel_error.is_none() {
                match &mut reducer {
                    Reducer::Extended(rate) => rate.receive(sample),
                    Reducer::Window(Kernel::Fold(step)) if sample.time_ms <= physical.start_ms => {
                        kernel_error = step
                            .replace_transition_anchor(sample, control, account)
                            .err()
                            .map(Into::into);
                    }
                    Reducer::Window(kernel) => {
                        kernel_error = kernel.receive(sample, control, account).err()
                    }
                }
            }
            Ok(())
        })?;
        if read == Read::Forward && !window.invariant {
            account.samples_read(units);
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
                .finish(control, account, |consume| {
                    reader.visit_members(Read::Replay, control, account, |index, sample| {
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
                |consume| {
                    reader.visit(Read::Replay, control, account, |sample| {
                        consume(numeric::at_tick(sample, window.matrix.end_ms))
                    })
                },
            )?,
        };
        Ok((result, units))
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
