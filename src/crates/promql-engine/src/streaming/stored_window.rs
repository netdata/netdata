// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window and publish its result on the query clock.
use super::*;
use crate::{
    matrix_reader::window_value,
    range_float::RateWindow,
    range_step::{Kernel, Pass},
    statistics::{add_units, repeated_units, weight},
    streaming::read_matrix,
};

#[derive(Clone, Copy, PartialEq)]
pub(super) struct StoredWindow {
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) output: Grid,
    pub(super) invariant: bool,
    pub(super) value_time_ms: i64,
    pub(super) source_end_ms: i64,
}

impl StoredWindow {
    pub(super) fn one_pass(function: RangeFunction) -> bool {
        matches!(
            function,
            RangeFunction::Fold(
                FoldKind::Count
                    | FoldKind::Present
                    | FoldKind::First
                    | FoldKind::Last
                    | FoldKind::Min
                    | FoldKind::Max
                    | FoldKind::Stdvar
                    | FoldKind::Stddev
                    | FoldKind::TsFirst
                    | FoldKind::TsLast
                    | FoldKind::TsMin
                    | FoldKind::TsMax
                    | FoldKind::Changes
                    | FoldKind::Resets
            ) | RangeFunction::Rate(RateFunction::Instant { .. })
                | RangeFunction::Numeric(
                    NumericRangeFunction::Deriv
                        | NumericRangeFunction::PredictLinear
                        | NumericRangeFunction::Smoothing
                )
        )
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
        let physical = RateWindow {
            start_ms: window.source_end_ms - self.schedule.width,
            end_ms: window.source_end_ms,
            range_ns: self.schedule.range_ns,
            start_timestamps: compiled.options.start_timestamps,
        };
        let projection = self.label_projection();
        let mut tick =
            ProductiveTick::new(None, false, compiled.options.delayed_name_removal, account);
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
        };
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            catalog
                .with_series(
                    self.selector,
                    ordinal,
                    |series| -> Result<(), ExecutionError> {
                        if let Some(value) = run.stored_value(window, physical, series)? {
                            tick.push(ordinal, value);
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
            account.samples_read(progress.units());
        }
        tick.publish(
            catalog,
            self.selector,
            projection,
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
    ) -> Result<Option<crate::result::OwnedValue>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        let mut kernel = Kernel::new(
            window.function,
            window.parameters,
            window.value_time_ms,
            physical.into(),
            account,
        );
        let mut units = 0;
        let mut kernel_error = None;
        // The matrix iterator finishes this member before its function can fail.
        read_matrix(
            series,
            self.scope.data_bounds,
            physical.start_ms,
            physical.end_ms,
            control,
            account,
            |sample| {
                if !sample.value.is_stale() {
                    let value = window_value(sample.value, sample.time_ms, physical.end_ms);
                    add_units(&mut units, weight(value), account);
                    if kernel_error.is_none() {
                        kernel_error = kernel
                            .receive(SampleRef { value, ..sample }, control, account)
                            .err();
                    }
                }
                Ok(())
            },
        )?;
        if !window.invariant {
            account.samples_read(units);
        }
        if let Some(error) = kernel_error {
            return Err(error.into());
        }
        if units == 0 {
            return Ok(None);
        }
        self.scope.prepared.sample_statistics_time(
            self.plan.fold,
            window.value_time_ms,
            control,
            account,
        )?;
        let Pass::Complete(result) = kernel.finish_pass(control, account)? else {
            return Err(ExecutionError::Internal);
        };
        self.progress.add(units);
        if result.annotations.iter().any(Option::is_some) {
            let name = projected_labels(series, LabelProjection::All, control, account)?.0;
            self.annotations(&result, window.parameters[0], name)?;
        }
        if let Some(value) = result.value {
            if self.plan.label_projection() != LabelProjection::All {
                let first = (series.label_count() != 0).then(|| series.label(0).name);
                crate::evaluator::check_reserved_name(first, account, control)?;
            }
            drop(result.float_samples);
            return Ok(Some(value));
        }
        Ok(None)
    }
}
