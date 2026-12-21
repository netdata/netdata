// SPDX-License-Identifier: GPL-3.0-or-later
// Statistics decoding and access epochs derive from pinned PromQL/storage; see NOTICE.
#[cfg(test)]
use crate::{
    base::accounting::MemoryKind,
    eval::{execution::ExecutionError, instant_select::InstantWindow},
    model::result::OwnedValue,
    storage::Series,
};
use crate::{
    base::accounting::QueryAccounting,
    eval::instant_select::Projector,
    histogram::stats::{Projection, StatisticsDecoder},
    model::value::SampleValueRef,
    storage::{Control, Interrupted, StorageError},
};

pub(crate) struct OwnedProjection {
    value: Projection,
    #[cfg_attr(
        not(test),
        expect(
            dead_code,
            reason = "a sample lease held for the value's lifetime; tests move it into ValueParts"
        )
    )]
    samples: crate::base::statistics::OwnedSamples,
}
impl OwnedProjection {
    pub(crate) fn as_ref(&self) -> SampleValueRef<'_> {
        self.value.as_ref()
    }

    fn new(value: Projection, account: &QueryAccounting) -> Self {
        Self {
            samples: crate::base::statistics::OwnedSamples::new(
                account,
                crate::base::statistics::weight(value.as_ref()),
            ),
            value,
        }
    }
}

pub(crate) struct ScheduledProjection<E>(StatisticsDecoder, std::marker::PhantomData<E>);
impl<E> Default for ScheduledProjection<E> {
    fn default() -> Self {
        Self(StatisticsDecoder::default(), std::marker::PhantomData)
    }
}
impl<E: From<StorageError> + From<Interrupted>> Projector for ScheduledProjection<E> {
    type Value = OwnedProjection;
    type Error = E;
    fn moved(&mut self) {
        self.0.moved();
    }
    fn clear(&mut self) {
        self.0.clear();
    }
    fn sample_units(&self, value: &OwnedProjection, _: SampleValueRef<'_>) -> u64 {
        crate::base::statistics::weight(value.value.as_ref())
    }
    fn project(
        &mut self,
        value: SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<OwnedProjection, E> {
        self.0
            .project(value, control, account)
            .map(|value| OwnedProjection::new(value, account))
            .map_err(Into::into)
    }
    fn project_with(
        &mut self,
        value: SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<OwnedProjection, E> {
        self.0
            .project_with(value, work)
            .map(|value| OwnedProjection::new(value, work.account()))
            .map_err(Into::into)
    }
}

/// Lookups from `window.first_lookup_ms` to `window.lookup_ms` every `step_ms`, in one walk through the
/// product's input and row; the value at the last lookup.
#[cfg(test)]
pub(crate) fn select<S: Series>(
    series: &S,
    window: InstantWindow,
    step_ms: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<(i64, i64, crate::base::statistics::ValueParts)>, StorageError> {
    let mut position_ms = window.first_lookup_ms;
    owned(
        crate::eval::series::select_scheduled(
            series,
            window,
            control,
            account,
            ScheduledProjection::<ExecutionError>::default(),
            || {
                if position_ms == window.lookup_ms {
                    Ok(None)
                } else {
                    position_ms = position_ms
                        .checked_add(step_ms)
                        .filter(|next| *next > position_ms && *next <= window.lookup_ms)
                        .ok_or(StorageError::Invalid("invalid instant replay schedule"))?;
                    Ok(Some(position_ms))
                }
            },
        )?,
        control,
        account,
    )
}

#[cfg(test)]
fn owned(
    selected: Option<(i64, i64, OwnedProjection)>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<(i64, i64, crate::base::statistics::ValueParts)>, StorageError> {
    selected
        .map(|(time, start, value)| {
            Ok((
                time,
                start,
                match value.value {
                    Projection::Float(float) => crate::base::statistics::ValueParts {
                        value: OwnedValue::Float(float),
                        float_samples: Some(value.samples),
                    },
                    histogram @ Projection::Histogram { .. } => {
                        crate::base::statistics::ValueParts::new(
                            OwnedValue::copy_from_checked(
                                histogram.as_ref(),
                                control,
                                account,
                                MemoryKind::Workspace,
                            )?,
                            account,
                        )
                    }
                },
            ))
        })
        .transpose()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        base::accounting::EngineAccounting,
        histogram::{COUNTER_RESET, FloatHistogram, NOT_RESET},
        model::value::STALE_NAN_BITS,
        storage::TimeBounds,
        testing::test_storage::{GeneratedSeries, counter},
    };
    use std::sync::atomic::Ordering;

    fn histogram(time_ms: i64, count: f64, hint: u8) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: hint,
                count,
                sum: count,
                zero_count: count,
                zero_threshold: 0.001,
                ..FloatHistogram::default()
            }),
        }
    }
    fn window() -> InstantWindow {
        InstantWindow {
            first_lookup_ms: 1000,
            lookup_ms: 5000,
            lookback_ms: 500,
            delta_ms: 500,
            unit_weight: false,
            data_bounds: TimeBounds {
                start_ms: 501,
                end_ms: 5000,
            },
        }
    }
    fn assert_closed(source: &GeneratedSeries, account: &QueryAccounting) {
        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
        assert_eq!(
            source.counters.opened.load(Ordering::Relaxed),
            source.counters.closed.load(Ordering::Relaxed)
        );
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn start_timestamps_follow_statistics_predecessors() {
        // Pinned vectorSelectorSingle returns the predecessor's start time after future access.
        fn sample(index: usize) -> Sample {
            Sample {
                start_time_ms: [77, 4100][index],
                ..histogram([900, 5000][index], [8.0, 4.0][index], NOT_RESET)
            }
        }
        for page in [1, 17, 1024] {
            for (count, lookup_ms, expected) in [
                (1, 1000, Some((900, 77))),
                (2, 1000, Some((900, 77))),
                (2, 1500, Some((900, 77))),
                (2, 1900, None),
                (2, 5000, Some((5000, 4100))),
            ] {
                let source = GeneratedSeries::new(count, page, sample);
                let account = EngineAccounting::default().query();
                let result = select(
                    &source,
                    InstantWindow {
                        lookup_ms,
                        lookback_ms: 1000,
                        delta_ms: 999,
                        data_bounds: TimeBounds {
                            start_ms: 1,
                            end_ms: 5000,
                        },
                        ..window()
                    },
                    lookup_ms - 1000,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(result.as_ref().map(|point| (point.0, point.1)), expected);
                drop(result);
                assert_closed(&source, &account);
            }
        }
    }

    #[test]
    fn future_access_cache_and_moving_seek_match_source_hints() {
        fn lookahead(index: usize) -> Sample {
            histogram([900, 5000][index], [8.0, 4.0][index], [NOT_RESET, 0][index])
        }
        fn endpoint(index: usize) -> Sample {
            histogram(
                [1000, 5000][index],
                [8.0, 4.0][index],
                [NOT_RESET, 0][index],
            )
        }
        fn moving(index: usize) -> Sample {
            histogram(
                [900, 2000, 5000][index],
                [8.0, 7.0, 4.0][index],
                [NOT_RESET, 0, 0][index],
            )
        }
        for page in [1, 17, 1024] {
            for (count, sample, expected) in [
                (2, lookahead as fn(usize) -> Sample, COUNTER_RESET),
                (2, endpoint, 0),
                (3, moving, 0),
            ] {
                let source = GeneratedSeries::new(count, page, sample);
                let account = EngineAccounting::default().query();
                let result = select(&source, window(), 4000, &Control::default(), &account)
                    .unwrap()
                    .unwrap();
                assert_eq!(result.0, 5000);
                let OwnedValue::Histogram(histogram) = &result.2.value else {
                    panic!("histogram output")
                };
                let histogram = histogram.as_ref();
                assert_eq!(histogram.reset_hint, expected);
                assert_eq!(histogram.count, 4.0);
                assert_eq!(histogram.zero_count.to_bits(), 0);
                assert_eq!(histogram.zero_threshold.to_bits(), 0);
                assert!(histogram.positive_buckets.is_none());
                drop(result);
                assert_closed(&source, &account);
            }
        }
    }

    #[test]
    fn float_and_stale_gaps_preserve_last_full_histogram() {
        fn sample(index: usize) -> Sample {
            match index {
                0 => histogram(900, 8.0, NOT_RESET),
                1 => Sample {
                    time_ms: 2000,
                    start_time_ms: 0,
                    value: SampleValue::Float(100.0),
                },
                2 => {
                    let mut sample = histogram(3000, 0.0, 0);
                    let SampleValue::FloatHistogram(h) = &mut sample.value else {
                        unreachable!()
                    };
                    h.sum = f64::from_bits(STALE_NAN_BITS);
                    sample
                }
                _ => histogram(5000, 4.0, 0),
            }
        }
        for page in [1, 17, 1024] {
            let source = GeneratedSeries::new(4, page, sample);
            let account = EngineAccounting::default().query();
            let result = select(
                &source,
                InstantWindow {
                    lookback_ms: 5000,
                    delta_ms: 5000,
                    data_bounds: TimeBounds {
                        start_ms: -3999,
                        end_ms: 5000,
                    },
                    ..window()
                },
                4000,
                &Control::default(),
                &account,
            )
            .unwrap()
            .unwrap();
            let OwnedValue::Histogram(h) = &result.2.value else {
                panic!("histogram output")
            };
            assert_eq!(h.as_ref().reset_hint, COUNTER_RESET);
            drop(result);
            assert_closed(&source, &account);
        }
    }

    #[test]
    fn eof_preserves_only_an_eligible_predecessor() {
        fn sample(_: usize) -> Sample {
            histogram(1000, 8.0, NOT_RESET)
        }
        for page in [1, 17, 1024] {
            for (lookup_ms, exists) in [(1000, true), (1499, true), (1500, false), (5000, false)] {
                let source = GeneratedSeries::new(1, page, sample);
                let account = EngineAccounting::default().query();
                let result = select(
                    &source,
                    InstantWindow {
                        lookup_ms,
                        ..window()
                    },
                    lookup_ms - 1000,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(result.is_some(), exists);
                drop(result);
                assert_closed(&source, &account);
            }
        }
    }

    #[test]
    fn long_history_has_constant_workspace_and_releases_failure_owners() {
        for page in [1, 17, 1024] {
            let mut peaks = Vec::new();
            for count in [1024, 100_000] {
                let source = GeneratedSeries::new(count, page, counter);
                let account = EngineAccounting::default().query();
                let result = select(
                    &source,
                    InstantWindow {
                        first_lookup_ms: 1000,
                        lookup_ms: count as i64 * 1000,
                        lookback_ms: 5000,
                        delta_ms: 5000,
                        unit_weight: false,
                        data_bounds: TimeBounds {
                            start_ms: -3999,
                            end_ms: count as i64 * 1000,
                        },
                    },
                    1000,
                    &Control::default(),
                    &account,
                )
                .unwrap()
                .unwrap();
                assert_eq!(result.0, count as i64 * 1000);
                drop(result);
                assert_closed(&source, &account);
                peaks.push(account.snapshot().memory[MemoryKind::Workspace as usize].peak);
                assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
            }
            assert_eq!(peaks[0], peaks[1]);
            let mut source = GeneratedSeries::new(100_000, page, counter);
            source.fail_page = Some(1);
            let account = EngineAccounting::default().query();
            assert!(matches!(
                select(
                    &source,
                    InstantWindow {
                        lookup_ms: 100_000_000,
                        data_bounds: TimeBounds {
                            start_ms: 501,
                            end_ms: 100_000_000
                        },
                        ..window()
                    },
                    1000,
                    &Control::default(),
                    &account
                ),
                Err(StorageError::Provider(_))
            ));
            assert_closed(&source, &account);
        }
    }
}
