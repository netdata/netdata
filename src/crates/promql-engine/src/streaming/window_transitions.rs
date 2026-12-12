// SPDX-License-Identifier: GPL-3.0-or-later
use super::{window::LiveSlots, *};
use crate::{
    accounting::AccountedBox,
    histogram_work::HistogramWork,
    range_reduce::{FoldError, Previous},
    range_step::{Output, fold_error},
    result::OwnedValue,
    statistics::{add_units, hold_float, weight},
    streaming::{Row, SeriesReader, SeriesSource},
};

#[derive(Default)]
struct Transition {
    units: u64,
    changes: i64,
}

pub(super) struct Transitions {
    windows: LiveSlots<Transition>,
    previous: Option<Previous>,
}

impl Transitions {
    pub(super) fn advance<S: SeriesSource>(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let arithmetic = Row::new(row.control, row.account);
        let mut failure = None;
        let result = scan.advance_forward(reader, tick, row, |sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                row.samples_read(weight(sample.value));
                if failure.is_none() {
                    failure = Self::receive(state, scan, operator, tick, sample, 0, &arithmetic, work).err();
                }
            }
            Ok(Some(sample.time_ms))
        });
        row.absorb(&arithmetic);
        result?;
        row.control.check()?;
        if let Some(error) = failure {
            return Err(error);
        }
        let (output, units) = Self::settle(state, scan, tick, row);
        Ok((output, units, None))
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn receive(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        sample: SampleRef<'_>,
        skip: usize,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let WindowOperator::Transitions { kind, start_timestamps, anchored: false, .. } = operator else {
            unreachable!("ordinary moving transitions");
        };
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower || sample.value.is_stale() {
            return Ok(());
        }
        let capacity = scan.live_capacity(tick);
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        if skip >= live {
            return Ok(());
        }
        if state.is_none() {
            *state = Some(AccountedBox::new(
                Self {
                    windows: LiveSlots::new(capacity, Transition::default, row.account)?,
                    previous: None,
                },
                &AllocationContext::new(row.account, MemoryKind::Workspace),
            ));
        }
        let state = state.as_mut().expect("transition slots");
        if state.previous.as_ref().is_some_and(|point| point.time_ms() <= lower) {
            state.previous = None;
        }
        let previous = state.previous.as_ref().map(Previous::time_ms);
        let changed = Previous::advance_with(
            &mut state.previous, sample, kind, start_timestamps, HistogramWork::streaming(row),
        ).map_err(fold_error)?;
        // Only windows that still contain the predecessor count this transition.
        let changed_windows = previous.filter(|_| changed)
            .map_or(0, |time| scan.live_memberships(time, lower, capacity));
        let units = weight(sample.value);
        for (offset, window) in state.windows.live_mut(live).enumerate().skip(skip) {
            add_units(&mut window.units, units, row.account);
            window.changes = window.changes.wrapping_add(i64::from(offset < changed_windows));
        }
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add((live - skip) as u64);
        Ok(())
    }

    pub(super) fn companion_error(
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        first: SampleRef<'_>,
        companion: SampleRef<'_>,
    ) -> Option<(i64, ExecutionError)> {
        if first.value.is_stale() || companion.value.is_stale() {
            return None;
        }
        let WindowOperator::Transitions { kind, .. } = operator else {
            unreachable!("ordinary moving transitions");
        };
        let visible = if first.time_ms == tick {
            tick.checked_add(scan.schedule.step_ms)?
        } else {
            tick
        };
        if visible > scan.ticks.end_ms || first.time_ms <= visible - scan.schedule.width {
            return None;
        }
        Some((visible, fold_error(FoldError::NonAdvancingMerge {
            kind, time_ms: first.time_ms,
        }).into()))
    }

    pub(super) fn settle(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        tick: i64,
        row: &Row,
    ) -> (Output, u64) {
        let Some(slots) = state else {
            return (Output::default(), 0);
        };
        let done = slots.windows.settle(Transition::default());
        if tick == scan.ticks.end_ms {
            *state = None;
        } else {
            let next_lower = tick + scan.schedule.step_ms - scan.schedule.width;
            if slots
                .previous
                .as_ref()
                .is_some_and(|point| point.time_ms() <= next_lower)
            {
                slots.previous = None;
            }
        }
        let value = (done.units != 0).then_some(OwnedValue::Float(done.changes as f64));
        let float_samples = value
            .as_ref()
            .and_then(|value| hold_float(row.account, value.as_ref()));
        (
            Output {
                value,
                float_samples,
                nonempty: done.units != 0,
                ..Output::default()
            },
            done.units,
        )
    }
}
