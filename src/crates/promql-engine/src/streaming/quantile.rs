// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{
    range_numeric::NumericRangeOutput,
    streaming::{SeriesReader, SeriesSource},
    temporal_quantile::{Pass, Step},
};

impl Plan {
    pub(super) fn scan_median(
        &self,
        query: &impl QueryProvider,
        series: &impl Series,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        #[cfg(feature = "qualification")]
        if query.has_retained_gauge() {
            let member = crate::storage::NativeReadMember {
                series: series.qualification_handle(),
                start_ms: bounds.start_ms,
                end_ms: bounds.end_ms,
            };
            if query.with_retained_gauge(&member, control, |native| {
                let source = crate::streaming::RetainedSource::new(native, bounds.start_ms);
                let reader = SeriesReader::new(source, bounds, account)?;
                self.median_windows(reader, query, bounds, control, account, emit)
            })? {
                return Ok(());
            }
        }
        let reader = crate::streaming::open_cursor(series, bounds, control, account)?;
        self.median_windows(reader, query, bounds, control, account, emit)
    }

    fn median_windows(
        &self,
        mut reader: SeriesReader<'_, impl SeriesSource>,
        query: &impl QueryProvider,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        emit: &mut impl FnMut(i64, Option<f64>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let mut tick = self.first;
        loop {
            control.check()?;
            let range = TimeBounds {
                start_ms: (tick - self.schedule.width + 1).max(bounds.start_ms),
                end_ms: tick.min(bounds.end_ms),
            };
            if range.start_ms <= range.end_ms {
                let (result, units) = median_window(&mut reader, query, range, control, account)?;
                emit(tick, result.value, units)?;
            } else {
                emit(tick, None, 0)?;
            }
            let next = tick
                .checked_add(self.schedule.step_ms)
                .filter(|&t| t <= self.last);
            if let Some(scanned) = reader.scanned_to() {
                let through = next.map_or(scanned, |t| (t - self.schedule.width).min(scanned));
                if reader.keep_from().is_some_and(|first| first <= through) {
                    reader.release_through(through, control)?;
                }
            }
            let Some(t) = next else {
                break;
            };
            tick = t;
        }
        Ok(())
    }
}

fn median_window(
    reader: &mut SeriesReader<'_, impl SeriesSource>,
    query: &impl QueryProvider,
    range: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(NumericRangeOutput, u64), ExecutionError> {
    let mut step = Step::new(0.5, account);
    let mut units = 0;
    let mut distinct = 0;
    let scanned = reader.scanned_to();
    let mut member = |sample: SampleRef<'_>, _: i64| -> Result<(), ExecutionError> {
        if !sample.value.is_stale() {
            if !matches!(sample.value, SampleValueRef::Float(_)) {
                return Err(
                    EvaluationError::Unsupported("streaming median needs a float series").into(),
                );
            }
            units += 1;
            if scanned.is_none_or(|last| sample.time_ms > last) {
                distinct += 1;
            }
        }
        Ok(step.receive(sample, control, account)?)
    };
    // Visit the previous window's suffix before reading new positions: ranks depend on source order.
    if let Some(last) = scanned.filter(|&last| last >= range.start_ms) {
        reader.replay(
            TimeBounds {
                end_ms: last.min(range.end_ms),
                ..range
            },
            control,
            &mut member,
        )?;
    }
    if scanned.is_none_or(|last| last < range.end_ms) {
        reader.advance_to(range.end_ms, control, member)?;
    }
    account.samples_read(distinct);
    loop {
        match step.finish_pass(control, account)? {
            Pass::Complete(result) => return Ok((result, units)),
            Pass::Replay => reader.replay(range, control, |sample, _| {
                Ok(step.receive(sample, control, account)?)
            })?,
            Pass::Backing(backing) => {
                let value = crate::temporary_float_bits::quantile(
                    query,
                    backing.count,
                    backing.plan,
                    control,
                    account,
                    |writer| {
                        reader.replay(range, control, |sample, _| {
                            if let SampleValueRef::Float(value) = sample.value
                                && !sample.value.is_stale()
                            {
                                writer.push(value.to_bits())?;
                            }
                            Ok(())
                        })
                    },
                )?;
                return Ok((step.backed_output(value, account), units));
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        storage::{Interrupted, ProviderResources},
        streaming::{Batch, Read},
        test_storage::{GeneratedSeries, NoTemporary},
        value::{Sample, SampleValue},
    };
    use std::{cell::Cell, ops::ControlFlow, sync::atomic::Ordering};

    #[test]
    fn a_partial_rank_replay_closes_the_failed_source() {
        struct InterruptedRank<'a> {
            cancelled: bool,
            replayed: &'a Cell<usize>,
        }
        impl SeriesSource for InterruptedRank<'_> {
            fn resources(&self) -> ProviderResources {
                ProviderResources {
                    held_bytes: 32,
                    shared_cache_bytes: 4096,
                }
            }
            fn visit(
                &mut self,
                read: Read,
                bounds: TimeBounds,
                control: &Control,
                mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
            ) -> Result<(), ExecutionError> {
                for t in bounds.start_ms..=bounds.end_ms {
                    if emit(Batch::Computed(SampleRef {
                        time_ms: t,
                        start_time_ms: 0,
                        value: SampleValueRef::Float(t as f64),
                    }))
                    .is_break()
                    {
                        break;
                    }
                    if read == Read::Replay {
                        self.replayed.set(self.replayed.get() + 1);
                        if self.cancelled {
                            control.cancellation.cancel();
                            control.check()?;
                        }
                        return Err(StorageError::Invalid("retained promise expired").into());
                    }
                }
                Ok(())
            }
            fn release_through(&mut self, _: i64, _: &Control) -> Result<(), ExecutionError> {
                Ok(())
            }
        }
        for cancelled in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let replayed = Cell::new(0);
            let bounds = TimeBounds {
                start_ms: 1,
                end_ms: 13,
            };
            let mut reader = SeriesReader::new(
                InterruptedRank {
                    cancelled,
                    replayed: &replayed,
                },
                bounds,
                &account,
            )
            .unwrap();
            let result = median_window(&mut reader, &NoTemporary, bounds, &control, &account);
            let expected = if cancelled {
                EvaluationError::Interrupted(Interrupted::Cancelled)
            } else {
                EvaluationError::Storage(StorageError::Invalid("retained promise expired"))
            };
            assert!(matches!(result, Err(ExecutionError::Evaluation(e)) if e == expected));
            assert_eq!(replayed.get(), 1);
            assert!(matches!(
                reader.replay(bounds, &Control::default(), |_, _| Ok(())),
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Invalid("stream closed after failure")
                )))
            ));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn an_exceptional_window_reports_unavailable_backing_and_closes_its_only_cursor() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let bounds = TimeBounds {
            start_ms: 1,
            end_ms: 13,
        };
        let input = GeneratedSeries::new(13, 3, |i| {
            let t = i as i64 + 1;
            let v = if t % 2 == 0 {
                t as f64
            } else {
                f64::from_bits(0x7ff8_0000_000f_c000 + t as u64)
            };
            Sample {
                time_ms: t,
                start_time_ms: 0,
                value: SampleValue::Float(v),
            }
        });
        let mut reader = crate::streaming::open_cursor(&input, bounds, &control, &account).unwrap();
        let result = median_window(&mut reader, &NoTemporary, bounds, &control, &account);
        assert!(
            matches!(result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(ref message))))
            if &message[..] == b"temporary float storage unavailable")
        );
        drop(result);
        drop(reader);
        assert_eq!(input.counters.opened.load(Ordering::Relaxed), 1);
        assert_eq!(input.counters.active.load(Ordering::Relaxed), 0);
        account.snapshot().assert_memory_released();
    }
}
