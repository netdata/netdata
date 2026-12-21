// SPDX-License-Identifier: GPL-3.0-or-later
use super::super::{window::LiveSlots, *};
use crate::{
    base::accounting::AccountedBox,
    base::statistics::{add_units, hold_float, weight},
    eval::series::{Row, SeriesReader, SeriesSource},
    functions::range::reduce::{FoldError, Previous},
    functions::range::step::{Output, fold_error},
    histogram::work::HistogramWork,
    model::result::OwnedValue,
};

#[derive(Default)]
struct Transition {
    units: u64,
    changes: i64,
}

pub(in super::super) struct Transitions {
    windows: LiveSlots<Transition>,
    active: Transition,
    previous: Option<Previous>,
}

impl Transitions {
    pub(in super::super) fn advance<S: SeriesSource>(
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
        let result = scan.advance_live(reader, tick, row, |&sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                row.samples_read(weight(sample.value));
                if failure.is_none() {
                    failure =
                        Self::receive(state, scan, operator, tick, sample, 0, &arithmetic, work)
                            .err();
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
    pub(in super::super) fn receive(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        sample: SampleRef<'_>,
        skip: usize,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let WindowOperator::Transitions {
            kind,
            start_timestamps,
            anchored: false,
            ..
        } = operator
        else {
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
                    active: Transition::default(),
                    previous: None,
                },
                &AllocationContext::new(row.account, MemoryKind::Workspace),
            ));
        }
        let state = state.as_deref_mut().expect("transition slots");
        if state
            .previous
            .as_ref()
            .is_some_and(|point| point.time_ms() <= lower)
        {
            state.previous = None;
        }
        let previous = state.previous.as_ref().map(Previous::time_ms);
        let changed = Previous::advance_with(
            &mut state.previous,
            sample,
            kind,
            start_timestamps,
            HistogramWork::streaming(row),
        )
        .map_err(fold_error)?;
        // Only windows that still contain the predecessor count this transition.
        let changed_windows = previous
            .filter(|_| changed)
            .map_or(0, |time| scan.live_memberships(time, lower, capacity));
        state.windows.credit(
            &mut state.active.units,
            skip..live,
            weight(sample.value),
            row.account,
            |slot| &mut slot.units,
        );
        if changed_windows > skip {
            // The pair leaves when its first member expires. Go's signed
            // change counter wraps independently of sample statistics.
            if skip == 0 {
                state.active.changes = state.active.changes.wrapping_add(1);
            } else {
                let head = &mut state.windows.at_mut(0).changes;
                *head = head.wrapping_sub(1);
            }
            let expiry = &mut state.windows.at_mut(changed_windows - 1).changes;
            *expiry = expiry.wrapping_add(1);
        }
        work.max_windows = work.max_windows.max(live as u64);
        work.folds = work.folds.saturating_add((live - skip) as u64);
        Ok(())
    }

    pub(in super::super) fn companion_error(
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
        Some((
            visible,
            fold_error(FoldError::NonAdvancingMerge {
                kind,
                time_ms: first.time_ms,
            })
            .into(),
        ))
    }

    pub(in super::super) fn settle(
        state: &mut Option<AccountedBox<Self>>,
        scan: &MovingScan,
        tick: i64,
        row: &Row,
    ) -> (Output, u64) {
        let Some(slots) = state.as_deref_mut() else {
            return (Output::default(), 0);
        };
        let expired = slots.windows.settle(Transition::default());
        let units = slots
            .windows
            .expire(&mut slots.active.units, expired.units, |slot| slot.units);
        let changes = slots.active.changes;
        slots.active.changes = changes.wrapping_sub(expired.changes);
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
        let value = (units != 0).then_some(OwnedValue::Float(changes as f64));
        let float_samples = value
            .as_ref()
            .and_then(|value| hold_float(row.account, value.as_ref()));
        (
            Output {
                value,
                float_samples,
                nonempty: units != 0,
                ..Output::default()
            },
            units,
        )
    }
}

#[derive(Default)]
struct AnchoredSlot {
    result: Transition,
    interior: bool,
}

struct AnchoredSeed {
    time_ms: i64,
    start_time_ms: i64,
    value: Result<OwnedValue, crate::storage::Interrupted>,
    units: u64,
}

#[derive(Default)]
pub(in super::super) struct AnchoredTransitions {
    windows: Option<LiveSlots<AnchoredSlot>>,
    previous: Option<Previous>,
    seed: Option<AnchoredSeed>,
}

impl AnchoredTransitions {
    pub(in super::super) fn seed(&mut self, sample: SampleRef<'_>, scan: &MovingScan, row: &Row) {
        if sample.time_ms > scan.ticks.end_ms || sample.value.is_stale() {
            return;
        }
        let sample = numeric::first_window_view(
            sample,
            Grid {
                start_ms: scan.ticks.start_ms,
                end_ms: scan.ticks.end_ms,
                interval_ms: scan.schedule.step_ms,
            },
        );
        self.seed = Some(AnchoredSeed {
            time_ms: sample.time_ms,
            start_time_ms: sample.start_time_ms,
            value: OwnedValue::from_sample_with(
                sample.value,
                row.account,
                MemoryKind::Workspace,
                HistogramWork::streaming(row),
            ),
            units: weight(sample.value),
        });
    }

    #[allow(clippy::too_many_arguments)]
    fn receive(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        tick: i64,
        nominal_start: i64,
        sample: SampleRef<'_>,
        units: u64,
        row: &Row,
        work: &mut WindowWork,
    ) -> Result<(), ExecutionError> {
        let lower = tick - scan.schedule.width;
        if sample.time_ms <= lower {
            return Ok(());
        }
        let WindowOperator::Transitions {
            kind,
            start_timestamps,
            ..
        } = operator
        else {
            unreachable!("anchored transitions");
        };
        let capacity = scan.live_capacity(tick);
        let live = scan.live_memberships(sample.time_ms, lower, capacity);
        let interior = |index: usize| {
            let shift = index as i64 * scan.schedule.step_ms;
            sample.time_ms > nominal_start.wrapping_add(shift)
        };
        if self.windows.is_none() {
            self.windows = Some(LiveSlots::new(
                capacity,
                AnchoredSlot::default,
                row.account,
            )?);
        }
        let previous_windows = self
            .previous
            .as_ref()
            .filter(|previous| previous.time_ms() > lower)
            .map_or(0, |previous| {
                scan.live_memberships(previous.time_ms(), lower, capacity)
            });
        let arithmetic = HistogramWork::streaming(row);
        let changed = if !(0..previous_windows.min(live)).any(interior) {
            Previous::replace_with(
                &mut self.previous,
                sample,
                kind == FoldKind::Resets && start_timestamps,
                arithmetic,
            )?;
            false
        } else {
            Previous::advance_with(
                &mut self.previous,
                sample,
                kind,
                start_timestamps,
                arithmetic,
            )
            .map_err(fold_error)?
        };
        for (index, window) in self
            .windows
            .as_mut()
            .expect("anchored windows")
            .live_mut(live)
            .enumerate()
        {
            add_units(&mut window.result.units, units, row.account);
            let interior = interior(index);
            window.interior |= interior;
            window.result.changes = window
                .result
                .changes
                .wrapping_add(i64::from(changed && interior && index < previous_windows));
            work.folds = work.folds.saturating_add(u64::from(interior));
        }
        work.max_windows = work.max_windows.max(live as u64);
        Ok(())
    }

    pub(in super::super) fn advance<S: SeriesSource>(
        &mut self,
        scan: &MovingScan,
        operator: WindowOperator,
        reader: &mut SeriesReader<S>,
        tick: i64,
        range_clock: Option<(i64, i64)>,
        row: &mut Row,
        work: &mut WindowWork,
    ) -> Result<(Output, u64, Option<i64>), ExecutionError> {
        let window = scan.schedule.rate_window(tick, false);
        let (request, offset) = range_clock.expect("anchored range clock");
        let nominal_start =
            crate::functions::range::float::RateInput::for_offset(window, request, offset)
                .range_start_ms;
        let mut failure = None;
        let mut prime = None;
        if let Some(seed) = self.seed.take_if(|seed| seed.time_ms <= tick) {
            prime = Some(seed.time_ms);
            failure = match seed.value {
                Ok(value) => self
                    .receive(
                        scan,
                        operator,
                        tick,
                        nominal_start,
                        SampleRef {
                            time_ms: seed.time_ms,
                            start_time_ms: seed.start_time_ms,
                            value: value.as_ref(),
                        },
                        seed.units,
                        row,
                        work,
                    )
                    .err(),
                Err(error) => Some(error.into()),
            };
        }
        scan.advance_live(reader, tick, row, |&sample, lower, grid, row| {
            let sample = numeric::first_window_view(sample, grid);
            if sample.time_ms > lower && !sample.value.is_stale() {
                let units = weight(sample.value);
                row.samples_read(units);
                if failure.is_none() {
                    failure = self
                        .receive(
                            scan,
                            operator,
                            tick,
                            nominal_start,
                            sample,
                            units,
                            row,
                            work,
                        )
                        .err();
                }
            }
            Ok(Some(sample.time_ms))
        })?;
        if let Some(prime) = prime
            && reader.scanned_to().is_some_and(|through| prime <= through)
        {
            reader.release_inclusive_row(prime, row)?;
        }
        row.control.check()?;
        if let Some(error) = failure {
            return Err(error);
        }
        let done = self
            .windows
            .as_mut()
            .map_or_else(AnchoredSlot::default, |windows| {
                windows.settle(AnchoredSlot::default())
            });
        if tick == scan.ticks.end_ms {
            self.previous = None;
            self.windows = None;
        } else if self.previous.as_ref().is_some_and(|point| {
            point.time_ms() <= tick + scan.schedule.step_ms - scan.schedule.width
        }) {
            self.previous = None;
        }
        let value = done
            .interior
            .then_some(OwnedValue::Float(done.result.changes as f64));
        let float_samples = value
            .as_ref()
            .and_then(|value| hold_float(row.account, value.as_ref()));
        Ok((
            Output {
                value,
                float_samples,
                nonempty: done.interior,
                ..Output::default()
            },
            done.result.units,
            None,
        ))
    }
}
