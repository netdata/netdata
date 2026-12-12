// SPDX-License-Identifier: GPL-3.0-or-later
use super::{window::LiveSlots, *};
use crate::{
    accounting::AccountedBox,
    histogram_work::HistogramWork,
    range_reduce::Previous,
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
        let WindowOperator::Transitions {
            kind,
            start_timestamps,
            anchored: false,
            ..
        } = operator
        else {
            unreachable!("ordinary moving transitions");
        };
        let capacity = scan.live_capacity(tick);
        let arithmetic = Row::new(row.control, row.account);
        let mut failure = None;
        let result = scan.advance_forward(reader, tick, row, |sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                let units = weight(sample.value);
                row.samples_read(units);
                if failure.is_none() {
                    let receive = (|| {
                        if state.is_none() {
                            let context =
                                AllocationContext::new(row.account, MemoryKind::Workspace);
                            *state = Some(AccountedBox::new(
                                Self {
                                    windows: LiveSlots::new(
                                        capacity,
                                        Transition::default,
                                        row.account,
                                    )?,
                                    previous: None,
                                },
                                &context,
                            ));
                        }
                        let state = state.as_mut().expect("transition slots");
                        let previous = state.previous.as_ref().map(Previous::time_ms);
                        let changed = Previous::advance_with(
                            &mut state.previous,
                            sample,
                            kind,
                            start_timestamps,
                            HistogramWork::streaming(&arithmetic),
                        )
                        .map_err(fold_error)?;
                        let live = scan.live_memberships(sample.time_ms, lower, capacity);
                        // A transition belongs to the windows containing the preceding point.
                        // The arrival time is already at or before every live window's right edge.
                        let changed_windows = previous
                            .filter(|&time| changed && time > lower)
                            .map_or(0, |time| scan.live_memberships(time, lower, capacity));
                        for (offset, window) in state.windows.live_mut(live).enumerate() {
                            add_units(&mut window.units, units, row.account);
                            window.changes = window
                                .changes
                                .wrapping_add(i64::from(offset < changed_windows));
                        }
                        work.max_windows = work.max_windows.max(live as u64);
                        work.folds = work.folds.saturating_add(live as u64);
                        Ok::<_, ExecutionError>(())
                    })();
                    failure = receive.err();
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
        let Some(slots) = state else {
            return Ok((Output::default(), 0, None));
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
        Ok((
            Output {
                value,
                float_samples,
                nonempty: done.units != 0,
                ..Output::default()
            },
            done.units,
            None,
        ))
    }
}
