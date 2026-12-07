// SPDX-License-Identifier: GPL-3.0-or-later
//! Adapter for existing repeatable, borrowed-page providers.
use super::*;
use crate::{
    statistics::weight,
    storage::{SampleCursor, Series},
    value::SampleValueRef,
};

type OwnedCursor<C> = ResourceOwner<C, <C as SampleCursor>::Owner>;

pub(crate) struct CursorSource<C: SampleCursor> {
    cursor: OwnedCursor<C>,
    maximum: usize,
    bounds: TimeBounds,
    // The physical cursor is after the whole batch even when the consumer stops inside it.
    next_at: Option<i64>,
    // Next logical start and first candidate position in the cursor's still-valid page.
    remainder: Option<(i64, usize)>,
    page_borrow: crate::accounting::MemoryLease,
    latest: ProviderResources,
    exhausted: bool,
}

/// Open one cursor for this use of the series. ABI4 providers can reread their
/// own input on replay. A native two-anchor provider can implement SeriesSource directly.
pub(crate) fn open_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<SeriesReader<CursorSource<S::Cursor<'a>>>, StorageError> {
    control.check()?;
    if bounds.start_ms > bounds.end_ms {
        return Err(StorageError::Invalid("invalid stream bounds"));
    }
    from_owner(
        own_cursor(series, bounds, control, account)?,
        bounds,
        account,
    )
}

fn own_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
) -> Result<OwnedCursor<S::Cursor<'a>>, StorageError> {
    account.provider_call();
    let cursor = series
        .cursor(bounds, control)
        .map_err(|e| e.accounted(account))?;
    let resources = cursor.resources();
    Ok(ResourceOwner::with_policy(cursor, resources, account))
}

fn from_owner<C: SampleCursor>(
    cursor: OwnedCursor<C>,
    bounds: TimeBounds,
    account: &QueryAccounting,
) -> Result<SeriesReader<CursorSource<C>>, StorageError> {
    let maximum = cursor.value.max_page_samples();
    let latest = cursor.value.resources();
    SeriesReader::new(
        CursorSource {
            cursor,
            maximum,
            bounds,
            next_at: Some(bounds.start_ms),
            remainder: None,
            page_borrow: account.hold(MemoryKind::BorrowedView, 0),
            latest,
            exhausted: false,
        },
        bounds,
        account,
    )
}

fn seek<C: SampleCursor>(
    cursor: &mut OwnedCursor<C>,
    time_ms: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), StorageError> {
    account.provider_call();
    let result = cursor.value.seek(time_ms, control);
    cursor.lease.update(cursor.value.resources());
    result.map_err(|error| error.accounted(account))
}

fn seek_stream<C: SampleCursor>(
    cursor: &mut OwnedCursor<C>,
    time_ms: i64,
    row: &mut Row,
    latest: &mut ProviderResources,
) -> Result<(), StorageError> {
    row.account.provider_call();
    let result = cursor.value.seek(time_ms, row.control);
    *latest = cursor.value.resources();
    result.map_err(|error| error.accounted(row.account))
}

fn next_page<'a, C: SampleCursor>(
    cursor: &'a mut OwnedCursor<C>,
    maximum: usize,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<SamplePage<'a>>, StorageError> {
    next_page_impl(cursor, maximum, control, account, None, None)
}

fn next_page_stream<'a, C: SampleCursor>(
    cursor: &'a mut OwnedCursor<C>,
    maximum: usize,
    row: &mut Row,
    latest: &mut ProviderResources,
) -> Result<Option<SamplePage<'a>>, StorageError> {
    let control = row.control;
    let account = row.account;
    next_page_impl(cursor, maximum, control, account, Some(row), Some(latest))
}

fn next_page_impl<'a, C: SampleCursor>(
    cursor: &'a mut OwnedCursor<C>,
    maximum: usize,
    control: &Control,
    account: &QueryAccounting,
    row: Option<&mut Row>,
    latest: Option<&mut ProviderResources>,
) -> Result<Option<SamplePage<'a>>, StorageError> {
    account.provider_call();
    let mut resources = cursor.value.resources();
    let streaming = row.is_some();
    let result = match row {
        Some(row) => cursor.value.next_with(row, &mut resources),
        None => cursor.value.next(control, &mut resources),
    };
    if let Some(latest) = latest {
        *latest = resources;
    }
    if !streaming {
        cursor.lease.update(resources);
    }
    let Some(mut page) = result.map_err(|error| error.accounted(account))? else {
        return Ok(None);
    };
    if page.resources != resources {
        return Err(StorageError::Invalid("inconsistent page resource snapshot"));
    }
    if page.samples.is_empty() || page.samples.len() > maximum {
        return Err(StorageError::Invalid("invalid cursor page size"));
    }
    page.resources = ProviderResources::default();
    Ok(Some(page))
}

fn observe_page(
    samples: PageSamples<'_>,
    row: &mut Row,
    borrow: &mut crate::accounting::MemoryLease,
) -> Result<(), ExecutionError> {
    if samples.is_empty() {
        return Err(StorageError::Invalid("invalid cursor page size").into());
    }
    if !matches!(samples, PageSamples::Adapted(_)) {
        row.account.page(samples.len());
    } else {
        borrow.resize(0);
    }
    page_bytes(samples, row.account, borrow)?;
    Ok(())
}

fn validate_reset_page(
    samples: PageSamples<'_>,
    bounds: TimeBounds,
    minimum: i64,
    row: &mut Row,
) -> Result<(), StorageError> {
    if !matches!(samples, PageSamples::Adapted(_)) {
        row.account.page(samples.len());
    }
    let mut borrow = row.account.hold(MemoryKind::BorrowedView, 0);
    page_bytes(samples, row.account, &mut borrow)?;
    let mut previous = None;
    for index in 0..samples.len() {
        crate::storage::validate_sample_fields::<StorageError>(
            samples.sample(index),
            bounds,
            minimum,
            None,
            &mut previous,
        )?;
        row.work(1);
    }
    Ok(())
}

/// Source membership is left-open. Sub-millisecond smoothing can place the initial
/// buffered seek one millisecond before the membership edge.
#[derive(Clone, Copy, PartialEq)]
pub(crate) struct MatrixInterval {
    pub(crate) lower_ms: i64,
    pub(crate) end_ms: i64,
    pub(crate) seek_ms: i64,
}

impl MatrixInterval {
    pub(crate) fn new(lower_ms: i64, end_ms: i64) -> Self {
        Self {
            lower_ms,
            end_ms,
            seek_ms: lower_ms,
        }
    }
}

/// A matrix uses the same left-open interval for its membership and arithmetic passes.
pub(crate) struct MatrixStream<S: SeriesSource> {
    stream: SeriesReader<S>,
    lower_ms: i64,
    end_ms: i64,
    statistics_only: bool,
}

impl<S: SeriesSource> MatrixStream<S> {
    pub(crate) fn new(stream: SeriesReader<S>, lower_ms: i64, end_ms: i64) -> Self {
        Self {
            stream,
            lower_ms,
            end_ms,
            statistics_only: false,
        }
    }

    pub(crate) fn with_statistics(mut self, enabled: bool) -> Self {
        self.statistics_only = enabled;
        self
    }

    pub(crate) fn visit(
        &mut self,
        read: Read,
        row: &Row,
        consume: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.visit_observed(read, row, |_| Ok(()), consume)
    }

    pub(crate) fn visit_observed(
        &mut self,
        read: Read,
        row: &Row,
        mut observe: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
        mut consume: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let bounds = self.stream.bounds();
        let mut vector_row = Row::new(row.control, row.account);
        let outcome = (|| {
            if read == Read::Forward {
                let through = self
                    .end_ms
                    .max(self.stream.bounds.start_ms)
                    .min(self.stream.bounds.end_ms);
                while self.stream.scanned_to() != Some(through) {
                    let Some(point) = self.stream.next_until(through, &mut vector_row)? else {
                        break;
                    };
                    observe(point.sample)?;
                }
            }
            // A new matrix pass starts a new statistics-decoder seek epoch.
            let mut decoder = self
                .statistics_only
                .then(crate::histogram_stats::StatisticsDecoder::default);
            let lower_ms = self.lower_ms;
            let end_ms = self.end_ms;
            self.stream
                .window(bounds.start_ms, &mut vector_row, &mut |point| {
                    let sample = point.sample;
                    if sample.time_ms > end_ms {
                        return Ok(ControlFlow::Break(()));
                    }
                    let projected = if let Some(decoder) = &mut decoder {
                        Some(decoder.next_with(
                            sample.value,
                            crate::histogram_work::HistogramWork::streaming(row),
                        )?)
                    } else {
                        None
                    };
                    if lower_ms < sample.time_ms {
                        let value = projected.as_ref().map_or(sample.value, |(v, _)| v.as_ref());
                        consume(SampleRef { value, ..sample })?;
                    }
                    Ok(ControlFlow::Continue(()))
                })
        })();
        row.absorb(&vector_row);
        outcome
    }

    /// Every numerical pass sees the same sequence of present, window-projected members.
    pub(crate) fn visit_members(
        &mut self,
        read: Read,
        row: &Row,
        mut consume: impl FnMut(u64, SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let end = self.end_ms;
        let mut index = 0;
        self.visit(read, row, |sample| {
            if !sample.value.is_stale() {
                let value = crate::matrix_reader::window_value(sample.value, sample.time_ms, end);
                consume(index, SampleRef { value, ..sample })?;
                index += 1;
            }
            Ok(())
        })
    }

    /// A raw extended matrix has already classified the entire window before replaying its interior.
    pub(crate) fn replay_floats_between(
        &mut self,
        lower_ms: i64,
        upper_ms: i64,
        row: &Row,
        mut emit: impl FnMut(i64, f64) -> Result<(), ExecutionError>,
    ) -> Result<u64, ExecutionError> {
        let start = lower_ms
            .saturating_add(1)
            .max(self.stream.bounds().start_ms);
        let end = upper_ms.saturating_sub(1).min(self.stream.bounds().end_ms);
        let mut count = 0;
        if start <= end {
            let mut vector_row = Row::new(row.control, row.account);
            let outcome = self.stream.window(start, &mut vector_row, &mut |point| {
                let sample = point.sample;
                if sample.time_ms > end {
                    return Ok(ControlFlow::Break(()));
                }
                let SampleValueRef::Float(value) = sample.value else {
                    return Err(
                        StorageError::Invalid("provider replay changed sample kinds").into(),
                    );
                };
                if !sample.value.is_stale() {
                    emit(sample.time_ms, value)?;
                    count += 1;
                }
                Ok(ControlFlow::Continue(()))
            });
            row.absorb(&vector_row);
            outcome?;
        }
        Ok(count)
    }

    pub(crate) fn sync_resources(&mut self) {
        self.stream.sync_resources();
    }

    pub(crate) fn close(&mut self, row: &Row) -> Result<(), ExecutionError> {
        self.stream.close(row)
    }

    pub(crate) fn release(mut self, row: &Row) -> Result<(), ExecutionError> {
        self.close(row)
    }

    fn consume(
        mut self,
        row: &Row,
        consume: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.visit(Read::Forward, row, consume)?;
        self.release(row)
    }
}

/// Prime the original matrix iterator's initial Reset and Seek on one ABI4 handle.
pub(crate) fn open_matrix<'a, S: Series>(
    series: &'a S,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<Option<MatrixStream<impl SeriesSource + 'a>>, ExecutionError> {
    control.check()?;
    prime_matrix(
        own_cursor(series, physical, control, account)?,
        physical,
        interval,
        control,
        account,
    )
}

/// Matrix readers observe the initial Reset and Seek before their forward walk.
pub(crate) fn open_window_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    initial_matrix: Option<MatrixInterval>,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<Option<SeriesReader<impl SeriesSource + 'a>>, ExecutionError> {
    control.check()?;
    let cursor = own_cursor(series, bounds, control, account)?;
    if let Some(window) = initial_matrix {
        let reader = prime_matrix(cursor, bounds, window, control, account)?;
        return Ok(reader.map(|matrix| matrix.stream));
    }
    Ok(Some(from_owner(cursor, bounds, account)?))
}

pub(crate) fn read_matrix<S: Series>(
    series: &S,
    physical: TimeBounds,
    lower_ms: i64,
    end_ms: i64,
    row: &Row,
    visit: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    if let Some(mut reader) = open_matrix(
        series,
        physical,
        MatrixInterval::new(lower_ms, end_ms),
        row.control,
        row.account,
    )? {
        reader.visit_observed(
            Read::Forward,
            row,
            |sample| {
                if lower_ms < sample.time_ms && sample.time_ms <= end_ms && !sample.value.is_stale()
                {
                    let value =
                        crate::matrix_reader::window_value(sample.value, sample.time_ms, end_ms);
                    row.samples_read(weight(value));
                }
                Ok(())
            },
            visit,
        )?;
        reader.release(row)?;
    }
    Ok(())
}

fn prime_matrix<'a, C: SampleCursor>(
    mut cursor: OwnedCursor<C>,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<Option<MatrixStream<CursorSource<C>>>, ExecutionError> {
    let MatrixInterval {
        lower_ms,
        end_ms,
        seek_ms,
    } = interval;
    let maximum = cursor.value.max_page_samples();
    let mut row = Row::new(control, account);
    if maximum == 0 {
        return Err(StorageError::Invalid("zero cursor page size").into());
    }
    let mut bounds = physical;
    // At the minimum timestamp the buffered iterator can use its Reset point directly.
    if seek_ms != i64::MIN || lower_ms == end_ms || bounds.start_ms > bounds.end_ms {
        let first = match next_page(&mut cursor, maximum, control, account) {
            Ok(Some(page)) => {
                validate_reset_page(page.samples, physical, physical.start_ms, &mut row)?;
                page.samples.sample(0).time_ms
            }
            Ok(None) => return control.check().map(|()| None).map_err(Into::into),
            // A zero-width matrix returns before checking the Reset iterator error.
            Err(StorageError::Provider(_)) if lower_ms == end_ms => {
                return control.check().map(|()| None).map_err(Into::into);
            }
            Err(error) => return Err(error.into()),
        };
        if lower_ms == end_ms {
            return control.check().map(|()| None).map_err(Into::into);
        }
        control.check()?;
        seek(&mut cursor, seek_ms, control, account)?;
        bounds.start_ms = first.max(seek_ms);
        if bounds.start_ms > bounds.end_ms {
            if let Some(page) = next_page(&mut cursor, maximum, control, account)? {
                validate_reset_page(page.samples, physical, bounds.start_ms, &mut row)?;
            }
            return control.check().map(|()| None).map_err(Into::into);
        }
    }
    Ok(Some(MatrixStream::new(
        from_owner(cursor, bounds, account)?,
        lower_ms,
        end_ms,
    )))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        accounting::EngineAccounting,
        evaluator::EvaluationError,
        value::{Sample, SampleValue},
    };
    use std::cell::Cell;

    struct StrictCursor {
        samples: Vec<Sample>,
        page_size: usize,
        first: usize,
        position: usize,
        ended: bool,
        cancel_on_page: bool,
        terminal_error: bool,
    }

    impl StrictCursor {
        fn new(times: &[i64]) -> Self {
            Self {
                samples: times
                    .iter()
                    .map(|&time_ms| Sample {
                        time_ms,
                        start_time_ms: 0,
                        value: SampleValue::Float(1.0),
                    })
                    .collect(),
                page_size: times.len(),
                first: 0,
                position: 0,
                ended: false,
                cancel_on_page: false,
                terminal_error: false,
            }
        }
    }

    impl SampleCursor for StrictCursor {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn max_page_samples(&self) -> usize {
            self.page_size
        }
        fn current_page(&self) -> Option<PageSamples<'_>> {
            (self.first < self.position && !self.ended)
                .then(|| PageSamples::Samples(&self.samples[self.first..self.position]))
        }
        fn seek(&mut self, time: i64, _: &Control) -> Result<(), StorageError> {
            self.position = self.samples.partition_point(|s| s.time_ms < time);
            self.first = self.position;
            self.ended = false;
            Ok(())
        }
        fn next(
            &mut self,
            control: &Control,
            resources: &mut ProviderResources,
        ) -> Result<Option<SamplePage<'_>>, StorageError> {
            *resources = self.resources();
            if self.ended {
                return Err(StorageError::Invalid("next after EOF without seek"));
            }
            if self.position == self.samples.len() {
                self.ended = true;
                if self.terminal_error {
                    return Err(StorageError::Provider(b"terminal fault".to_vec().into()));
                }
                return Ok(None);
            }
            if self.cancel_on_page {
                control.cancellation.cancel();
            }
            self.first = self.position;
            self.position = (self.first + self.page_size).min(self.samples.len());
            Ok(Some(SamplePage {
                samples: PageSamples::Samples(&self.samples[self.first..self.position]),
                resources: *resources,
            }))
        }
    }

    #[test]
    fn cursor_source_owns_no_second_lease_while_cursor_policy_is_preserved() {
        fn tracked_cursor<T: SampleCursor<Owner = crate::storage::TrackResources>>() {}
        fn self_accounted_source<T: SeriesSource<Owner = crate::storage::SelfAccounting>>() {}
        tracked_cursor::<StrictCursor>();
        self_accounted_source::<CursorSource<StrictCursor>>();
        assert_eq!(std::mem::size_of::<crate::storage::SelfAccounting>(), 0);
        assert_eq!(
            std::mem::size_of::<crate::storage::TrackResources>(),
            std::mem::size_of::<crate::storage::ResourceLease>()
        );
        type Source = CursorSource<StrictCursor>;
        assert_eq!(
            std::mem::size_of::<ResourceOwner<Source, crate::storage::TrackResources>>()
                - std::mem::size_of::<ResourceOwner<Source, crate::storage::SelfAccounting>>(),
            std::mem::size_of::<crate::storage::ResourceLease>()
        );
    }

    #[test]
    fn matrix_arithmetic_replays_stop_at_an_exact_stale_endpoint() {
        let control = Control::default();
        let account = EngineAccounting::default().query();
        let mut cursor = StrictCursor::new(&[1, 2, 3]);
        cursor.samples[2].value = SampleValue::Float(f64::from_bits(crate::value::STALE_NAN_BITS));
        cursor.page_size = 1;
        cursor.terminal_error = true;
        let mut reader = prime_matrix(
            ResourceOwner::new(cursor, ProviderResources::default(), &account),
            TimeBounds {
                start_ms: 1,
                end_ms: 3,
            },
            MatrixInterval::new(1, 3),
            &control,
            &account,
        )
        .unwrap()
        .unwrap();
        let mut row = Row::new(&control, &account);
        for read in [Read::Forward, Read::Replay, Read::Replay] {
            let mut observed = Vec::new();
            reader
                .visit(read, &mut row, |sample| {
                    observed.push((sample.time_ms, sample.value.is_stale()));
                    Ok(())
                })
                .unwrap();
            assert_eq!(observed, [(2, false), (3, true)]);
        }
        reader.release(&mut row).unwrap();
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn clipped_forward_reads_reborrow_only_the_unread_positions() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut cursor = StrictCursor::new(&[1, 3, 7, 9, 11, 13, 16]);
        cursor.page_size = 3;
        cursor.terminal_error = true;
        let mut reader = from_owner(
            ResourceOwner::new(cursor, ProviderResources::default(), &account),
            TimeBounds {
                start_ms: 0,
                end_ms: 17,
            },
            &account,
        )
        .unwrap();
        let mut received = Vec::new();
        for (tick, next, fetched, calls) in [
            (2, Some(3), 3, 1),
            (3, Some(7), 3, 1),
            (6, Some(7), 3, 1),
            (9, Some(11), 6, 2),
        ] {
            let endpoint = reader
                .advance_to_endpoint(tick, &control, &account, |s, _| {
                    received.push(s.time_ms);
                    Ok(())
                })
                .unwrap();
            assert_eq!(endpoint.next_sample_ms, next);
            assert_eq!(account.snapshot().samples_fetched, fetched);
            assert_eq!(account.snapshot().provider_calls, calls);
        }
        assert_eq!(received, [1, 3, 7, 9]);
        reader.release_through(2, &control, &account).unwrap();
        received.clear();
        reader
            .replay(
                TimeBounds {
                    start_ms: 3,
                    end_ms: 7,
                },
                &control,
                &account,
                |s, _| {
                    received.push(s.time_ms);
                    Ok(())
                },
            )
            .unwrap();
        assert_eq!(received, [3, 7]);
        assert_eq!(account.snapshot().provider_calls, 4);
        received.clear();
        reader
            .advance_to_endpoint(16, &control, &account, |s, _| {
                received.push(s.time_ms);
                Ok(())
            })
            .unwrap();
        assert_eq!(received, [11, 13, 16]);
        let failure = reader.advance_to(17, &control, &account, |_, _| {
            panic!("past the last sample")
        });
        assert!(
            matches!(failure, Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(ref message))) ) if &message[..] == b"terminal fault")
        );
        drop(failure);
        drop(reader);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn forward_after_replay_reborrows_the_remaining_page_after_polling() {
        for (page_size, cancel, extra_calls) in [(3, false, 0), (2, false, 1), (3, true, 0)] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut cursor = StrictCursor::new(&[1, 3, 7, 9]);
            cursor.page_size = page_size;
            let mut reader = from_owner(
                ResourceOwner::new(cursor, ProviderResources::default(), &account),
                TimeBounds {
                    start_ms: 0,
                    end_ms: 11,
                },
                &account,
            )
            .unwrap();
            reader
                .advance_window(3, &control, &account, |_, _| Ok(()))
                .unwrap();
            reader
                .replay_window(1, 3, &control, &account, |_, _| Ok(()))
                .unwrap();
            let before = account.snapshot();
            if cancel {
                control.cancellation.cancel();
            }
            let mut received = Vec::new();
            let next = reader.advance_window(7, &control, &account, |s, _| {
                received.push(s.time_ms);
                Ok(())
            });
            let after = account.snapshot();
            assert_eq!(after.provider_calls, before.provider_calls + extra_calls);
            assert_eq!(
                after.memory[MemoryKind::BorrowedView as usize].peak,
                before.memory[MemoryKind::BorrowedView as usize].peak
            );
            if cancel {
                assert!(matches!(
                    next,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(_)))
                ));
                assert!(received.is_empty());
            } else {
                next.unwrap();
                reader
                    .advance_window(9, &control, &account, |s, _| {
                        received.push(s.time_ms);
                        Ok(())
                    })
                    .unwrap();
                assert_eq!(received, [7, 9]);
            }
            drop(reader);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn entire_clipped_page_is_observed_even_when_its_publication_cancels() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut cursor = StrictCursor::new(&[0, 8]);
        cursor.cancel_on_page = true;
        let mut reader = from_owner(
            ResourceOwner::new(cursor, ProviderResources::default(), &account),
            TimeBounds {
                start_ms: 0,
                end_ms: 10,
            },
            &account,
        )
        .unwrap();
        let result = reader.advance_to(5, &control, &account, |_, _| {
            panic!("cancelled page delivered")
        });
        assert!(matches!(
            result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(_)))
        ));
        let observed = account.snapshot();
        assert_eq!(
            observed.memory[MemoryKind::BorrowedView as usize].peak,
            (2 * size_of::<Sample>()) as u64
        );
        assert_eq!(reader.scanned_to(), None);
        observed.assert_memory_released();
    }

    #[test]
    fn a_terminal_cursor_can_still_certify_later_empty_intervals() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut reader = from_owner(
            ResourceOwner::new(
                StrictCursor::new(&[0]),
                ProviderResources::default(),
                &account,
            ),
            TimeBounds {
                start_ms: 0,
                end_ms: 10,
            },
            &account,
        )
        .unwrap();
        reader
            .advance_to(5, &control, &account, |s, _| {
                assert_eq!(s.time_ms, 0);
                Ok(())
            })
            .unwrap();
        reader
            .advance_to(10, &control, &account, |_, _| panic!("empty tail"))
            .unwrap();
        reader
            .replay(
                TimeBounds {
                    start_ms: 8,
                    end_ms: 10,
                },
                &control,
                &account,
                |_, _| panic!("empty replay"),
            )
            .unwrap();
        assert_eq!(reader.scanned_to(), Some(10));
        drop(reader);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn matrix_reset_errors_precede_seek_errors_and_release_the_cursor() {
        struct MatrixCursor<'a> {
            cursor: StrictCursor,
            reset_fails: bool,
            seek_fails: bool,
            seek_called: &'a Cell<bool>,
            closed: &'a Cell<bool>,
        }

        impl SampleCursor for MatrixCursor<'_> {
            type Owner = crate::storage::TrackResources;
            fn resources(&self) -> ProviderResources {
                self.cursor.resources()
            }
            fn max_page_samples(&self) -> usize {
                self.cursor.max_page_samples()
            }
            fn current_page(&self) -> Option<PageSamples<'_>> {
                self.cursor.current_page()
            }
            fn seek(&mut self, time: i64, control: &Control) -> Result<(), StorageError> {
                // Step 4 owns removing the interim ABI4 replay seek to the retained lower bound.
                if time == 1 {
                    return self.cursor.seek(time, control);
                }
                assert_eq!(time, 0);
                assert!(!self.seek_called.replace(true));
                if self.seek_fails {
                    return Err(StorageError::Provider(b"seek fault".to_vec().into()));
                }
                self.cursor.seek(time, control)
            }
            fn next(
                &mut self,
                control: &Control,
                resources: &mut ProviderResources,
            ) -> Result<Option<SamplePage<'_>>, StorageError> {
                if self.reset_fails {
                    *resources = self.resources();
                    return Err(StorageError::Provider(b"reset fault".to_vec().into()));
                }
                self.cursor.next(control, resources)
            }
        }

        impl Drop for MatrixCursor<'_> {
            fn drop(&mut self) {
                self.closed.set(true);
            }
        }

        for (reset_fails, seek_fails, end, failed_callback, expected, did_seek) in [
            (true, true, 2, false, Some(b"reset fault".as_slice()), false),
            (false, true, 2, false, Some(b"seek fault".as_slice()), true),
            (true, true, 0, false, None, false),
            (false, false, 2, true, Some(b"sink fault".as_slice()), true),
        ] {
            let account = EngineAccounting::default().query();
            let seek_called = Cell::new(false);
            let closed = Cell::new(false);
            let cursor = MatrixCursor {
                cursor: StrictCursor::new(&[1, 2]),
                reset_fails,
                seek_fails,
                seek_called: &seek_called,
                closed: &closed,
            };
            let resources = cursor.resources();
            let result = prime_matrix(
                ResourceOwner::new(cursor, resources, &account),
                TimeBounds {
                    start_ms: 1,
                    end_ms: 2,
                },
                MatrixInterval::new(0, end),
                &Control::default(),
                &account,
            )
            .and_then(|stream| {
                if let Some(stream) = stream {
                    let control = Control::default();
                    let mut row = Row::new(&control, &account);
                    stream.consume(&mut row, |sample| {
                        assert!(failed_callback);
                        assert_eq!(sample.time_ms, 1);
                        Err(ExecutionError::Sink(b"sink fault".to_vec().into()))
                    })?;
                }
                Ok(())
            });
            let observed = match &result {
                Ok(()) => None,
                Err(ExecutionError::Sink(bytes)) if failed_callback => Some(&bytes[..]),
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(bytes),
                ))) => Some(&bytes[..]),
                outcome => panic!("unexpected matrix reader outcome: {outcome:?}"),
            };
            assert_eq!(observed, expected);
            assert_eq!(seek_called.get(), did_seek);
            assert!(closed.get());
            drop(result);
            account.snapshot().assert_memory_released();
        }
    }
}

impl<C: SampleCursor> CursorSource<C> {
    fn sync_resources(&mut self) {
        self.cursor.lease.update(self.latest);
    }
}

impl<C: SampleCursor> SeriesSource for CursorSource<C> {
    type Owner = crate::storage::SelfAccounting;

    fn seek_consuming(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let mut row = Row::new(control, account);
        self.seek_consuming_row(time_ms, &mut row)
    }

    fn seek_consuming_row(&mut self, time_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        if time_ms <= self.bounds.end_ms
            && let Some((at, first)) = self.remainder
            && at <= time_ms
            && let Some(samples) = self.cursor.value.current_page()
            && !samples.is_empty()
            && samples.sample(samples.len() - 1).time_ms >= time_ms
        {
            // A logical seek within the retained page only advances its read position.
            self.next_at = Some(time_ms);
            self.remainder = Some((at, first));
            self.exhausted = false;
            return Ok(());
        }
        seek_stream(&mut self.cursor, time_ms, row, &mut self.latest)?;
        self.next_at = Some(time_ms);
        self.remainder = None;
        self.page_borrow.resize(0);
        self.exhausted = false;
        if time_ms > self.bounds.end_ms {
            // Seeking past the range still observes the provider's terminal operation.
            if let Some(page) =
                next_page_stream(&mut self.cursor, self.maximum, row, &mut self.latest)?
            {
                validate_reset_page(page.samples, self.bounds, time_ms, row)?;
            }
            self.exhausted = true;
        }
        Ok(())
    }

    // The cursor lease observes each physical operation, including seeks and terminal errors.
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn sync_resources(&mut self) {
        CursorSource::sync_resources(self);
    }
    fn exhausted(&self) -> bool {
        self.exhausted
    }
    fn max_page_samples(&self) -> usize {
        self.maximum
    }

    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<Option<Point<'_>>, ExecutionError> {
        let start = bounds.start_ms;
        let remainder = self.remainder.take().filter(|(at, _)| *at <= start);
        if let Some((_, mut first)) = remainder {
            let samples = self
                .cursor
                .value
                .current_page()
                .ok_or(StorageError::Invalid("missing current cursor page"))?;
            if samples.len() > self.maximum {
                return Err(StorageError::Invalid("invalid current cursor position").into());
            }
            // A replay page can start before the retained lower bound. Skip that prefix once.
            while first < samples.len() && samples.sample(first).time_ms < start {
                first += 1;
                row.work(1);
            }
            if first >= samples.len() {
                return Err(StorageError::Invalid("invalid current cursor position").into());
            }
            let sample = samples.sample(first);
            if sample.time_ms < start {
                return Err(
                    StorageError::Invalid("current cursor position moved backwards").into(),
                );
            }
            if sample.time_ms > bounds.end_ms {
                self.remainder = bounds.end_ms.checked_add(1).map(|time| (time, first));
                return Ok(None);
            }
            let next = first + 1;
            self.remainder = sample
                .time_ms
                .checked_add(1)
                .and_then(|time| (next < samples.len()).then_some((time, next)));
            return checked_point(sample, samples.rollup_interval_ms()).map(Some);
        }
        if self.exhausted {
            return Ok(None);
        }
        if start > bounds.end_ms && bounds.end_ms == self.bounds.end_ms {
            // Only the opening endpoint requires terminal EOF; an interior empty interval
            // retains its first successor for the next scheduled lookup.
            self.page_borrow.resize(0);
            if next_page_stream(&mut self.cursor, self.maximum, row, &mut self.latest)?.is_some() {
                return Err(StorageError::Invalid("cursor page beyond opening bounds").into());
            }
            self.exhausted = true;
            self.next_at = None;
            return Ok(None);
        }
        if self.next_at.is_some_and(|next| next != start) {
            seek_stream(&mut self.cursor, start, row, &mut self.latest)?;
        }
        self.page_borrow.resize(0);
        let Some(page) = next_page_stream(&mut self.cursor, self.maximum, row, &mut self.latest)?
        else {
            self.exhausted = true;
            self.next_at = None;
            return Ok(None);
        };
        let samples = page.samples;
        if samples.len() > self.maximum {
            return Err(StorageError::Invalid("invalid cursor page size").into());
        }
        observe_page(samples, row, &mut self.page_borrow)?;
        let last = samples.sample(samples.len() - 1).time_ms;
        self.next_at = last.checked_add(1);
        let sample = samples.sample(0);
        if sample.time_ms > bounds.end_ms {
            self.remainder = bounds.end_ms.checked_add(1).map(|time| (time, 0));
            return Ok(None);
        }
        self.remainder = sample
            .time_ms
            .checked_add(1)
            .and_then(|time| (samples.len() > 1).then_some((time, 1)));
        checked_point(sample, samples.rollup_interval_ms()).map(Some)
    }

    fn next_sample_ms(&self) -> Option<i64> {
        let (at, mut first) = self.remainder?;
        self.cursor.value.current_page().and_then(|samples| {
            while first < samples.len() && samples.sample(first).time_ms < at {
                first += 1;
            }
            (first < samples.len()).then(|| samples.sample(first).time_ms)
        })
    }

    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        let mut row = Row::new(control, account);
        self.visit_row(read, bounds, &mut row, visit)
    }

    fn visit_row(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        row: &mut Row,
        mut visit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.exhausted = false;
        if read == Read::Replay {
            self.page_borrow.resize(0);
        }
        let maximum = self.maximum;
        let remainder = self
            .remainder
            .take()
            .filter(|(at, _)| read == Read::Forward && *at == bounds.start_ms);
        if let Some((_, first)) = remainder
            && let Some(samples) = self.cursor.value.current_page()
        {
            if first >= samples.len() || samples.len() > maximum {
                return Err(StorageError::Invalid("invalid current cursor page").into());
            }
            let last = samples.sample(samples.len() - 1).time_ms;
            let mut start = first;
            let mut after = first;
            let mut validation_work = 0;
            while after < samples.len() {
                validation_work += 1;
                let time = samples.sample(after).time_ms;
                if time > bounds.end_ms {
                    break;
                }
                after += 1;
                if time < bounds.start_ms {
                    start = after;
                }
            }
            row.work(validation_work);
            // A selector may inspect its first later timestamp to skip subsequent empty ticks.
            let end = after + usize::from(after < samples.len());
            let stopped = start < end
                && visit(Batch::CurrentPage(CurrentPage {
                    samples,
                    range: start..end,
                }))
                .is_break();
            if after < samples.len() {
                self.remainder = bounds.end_ms.checked_add(1).map(|t| (t, after));
                return Ok(());
            }
            if stopped || (last >= bounds.end_ms && bounds.end_ms < self.bounds.end_ms) {
                return Ok(());
            }
        } else if read == Read::Replay || self.next_at != Some(bounds.start_ms) {
            seek_stream(&mut self.cursor, bounds.start_ms, row, &mut self.latest)?;
        }
        loop {
            let Some(page) = next_page_stream(&mut self.cursor, maximum, row, &mut self.latest)?
            else {
                self.exhausted = true;
                // A later operation repositions this handle before reading after EOF.
                self.next_at = None;
                return Ok(());
            };
            let samples = page.samples;
            let last = samples.sample(samples.len() - 1).time_ms;
            let stopped = visit(Batch::Page(page)).is_break();
            self.next_at = last.checked_add(1);
            // A forward continuation can reborrow the unread suffix of a replay page too.
            if last > bounds.end_ms {
                self.remainder = bounds.end_ms.checked_add(1).map(|t| (t, 0));
            }
            // At the end of the opening bounds, observe terminal provider errors as well as EOF.
            if stopped || (last >= bounds.end_ms && bounds.end_ms < self.bounds.end_ms) {
                return Ok(());
            }
        }
    }

    fn release_through(
        &mut self,
        _: i64,
        _control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        // ABI4 owns its current page and has no separate release notification.
        Ok(())
    }
}
