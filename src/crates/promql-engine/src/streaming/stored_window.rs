// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window and publish its result on the query clock.
use super::*;
use crate::{
    range_extended::ForwardRate,
    range_float::{RateKind, RateWindow},
    range_step::Kernel,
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
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        notes: &mut AnnotationBuilder,
    ) -> Result<(), ExecutionError> {
        let _inner = account.phase(crate::statistics::Phase::Inner);
        let physical = self
            .schedule
            .rate_window(window.source_end_ms, compiled.options.start_timestamps);
        let projection = self.projection;
        let mut tick =
            ProductiveTick::new(None, false, compiled.options.delayed_name_removal, account);
        let mut missing = self
            .absence
            .map(|arg| MissingTicks::new(arg, window.output, window.invariant, account));
        let progress = PrimaryProgress::new(account, 0, !window.invariant);
        let mut run = FoldRun {
            plan: self,
            compiled,
            scope,
            progress: &progress,
            notes,
            control,
            account,
            work: WindowWork::default(),
            map_effects: MapEffects::new(&self.maps, compiled, control, account),
        };
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            catalog
                .with_series(
                    self.selector,
                    ordinal,
                    |series| -> Result<(), ExecutionError> {
                        let Some(value) =
                            run.stored_value(window, physical, series, catalog.query())?
                        else {
                            return Ok(());
                        };
                        if let Some(missing) = &mut missing {
                            missing.present(window.value_time_ms, control, account)?;
                            missing.finish_member(control, account)?;
                            return Ok(());
                        }
                        let sample = SelectorPoint {
                            time_ms: window.value_time_ms,
                            start_time_ms: 0,
                            value: SelectorValue::Owned(value),
                        };
                        if let Some(value) =
                            run.map_effects
                                .apply(sample, window.value_time_ms, ordinal, || {
                                    Ok(maps::series_label(series, b"__name__", control, account)?
                                        .unwrap_or_default())
                                })?
                        {
                            tick.push(ordinal, value.into_owned(control, account)?);
                        }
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
                compiled.options.delayed_name_removal,
                sink,
                control,
                account,
            );
        }
        tick.publish(
            catalog,
            self.selector,
            SeriesLabels::Projected(projection),
            window.output,
            sink,
            control,
            account,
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
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let bounds = self.scope.data_bounds;
        #[cfg(feature = "qualification")]
        if window.extended_rate.is_none()
            && query.has_retained_gauge()
            && (matches!(
                window.function,
                RangeFunction::Numeric(NumericRangeFunction::Mad | NumericRangeFunction::Quantile)
            ) || matches!(window.function, RangeFunction::Rate(kind) if kind.checks_counter_name()))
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
                    MatrixStream::new(reader, window.matrix.lower_ms, window.matrix.end_ms),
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
        self.evaluate_stored(window, physical, series, query, reader)
    }

    fn evaluate_stored(
        &mut self,
        window: StoredWindow,
        physical: RateWindow,
        series: &impl Series,
        query: &impl QueryProvider,
        reader: MatrixStream<'_, impl SeriesSource>,
    ) -> Result<Option<ValueParts>, ExecutionError> {
        let mut reader = reader.with_statistics(self.plan.statistics_only);
        let (control, account) = (self.control, self.account);
        enum Reducer {
            Window(Kernel),
            Extended(ForwardRate),
        }
        let mut reducer = match window.extended_rate {
            Some((kind, smoothed)) => {
                Reducer::Extended(ForwardRate::new(physical.into(), kind, smoothed, account))
            }
            None => Reducer::Window(Kernel::new(
                window.function,
                window.parameters,
                window.value_time_ms,
                physical.into(),
                account,
            )),
        };
        let read_end = window.matrix.end_ms;
        let mut units = 0;
        let mut kernel_error = None;
        // The matrix iterator finishes this member before its function can fail.
        reader.visit(Read::Forward, control, |sample| {
            if !sample.value.is_stale() {
                let sample = numeric::at_tick(sample, read_end);
                add_units(&mut units, weight(sample.value), account);
                if kernel_error.is_none() {
                    match &mut reducer {
                        Reducer::Extended(rate) => rate.receive(sample),
                        Reducer::Window(Kernel::Fold(step))
                            if sample.time_ms <= physical.start_ms =>
                        {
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
            }
            Ok(())
        })?;
        if !window.invariant {
            account.samples_read(units);
        }
        if let Some(error) = kernel_error {
            return Err(error.into());
        }
        if units == 0 {
            reader.release(control)?;
            return Ok(None);
        }
        self.scope.prepared.sample_statistics_time(
            self.plan.fold,
            window.value_time_ms,
            control,
            account,
        )?;
        let mut result = match reducer {
            Reducer::Extended(rate) => rate
                .finish(control, account, |consume| {
                    let mut index = 0;
                    reader.visit(Read::Replay, control, |sample| {
                        if !sample.value.is_stale() {
                            consume(index, numeric::at_tick(sample, read_end))?;
                            index += 1;
                        }
                        Ok(())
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
                    reader.visit(Read::Replay, control, |sample| {
                        consume(numeric::at_tick(sample, read_end))
                    })
                },
            )?,
        };
        reader.release(control)?;
        self.progress.add(units);
        if result.invalid_quantile
            || result.annotations.iter().any(Option::is_some)
            || matches!(window.function, RangeFunction::Rate(kind) if kind.checks_counter_name())
        {
            let name = projected_labels(series, LabelProjection::All, control, account)?.0;
            result.check_counter_name(window.function, name);
            self.annotations(&result, window.parameters[0], name)?;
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
