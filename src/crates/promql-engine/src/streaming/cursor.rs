// SPDX-License-Identifier: GPL-3.0-or-later
//! Adapter for existing repeatable, borrowed-page providers.
use super::*;
use crate::storage::{SampleCursor, Series};

struct CursorSource<'a, C> {
    cursor: ResourceOwner<C>,
    bounds: TimeBounds,
    account: &'a QueryAccounting,
    // A clipped page cannot be borrowed across operations. Seek when its suffix is needed.
    next_at: Option<i64>,
    exhausted: bool,
}

/// Open one cursor for this use of the series. ABI4 providers can reread their
/// own input on replay. A native two-anchor provider can implement SeriesSource directly.
pub fn open_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<SeriesReader<'a, impl SeriesSource + 'a>, StorageError> {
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
) -> Result<ResourceOwner<S::Cursor<'a>>, StorageError> {
    account.provider_call();
    let cursor = series
        .cursor(bounds, control)
        .map_err(|e| e.accounted(account))?;
    let resources = cursor.resources();
    Ok(ResourceOwner::new(cursor, resources, account))
}

fn from_owner<C: SampleCursor>(
    cursor: ResourceOwner<C>,
    bounds: TimeBounds,
    account: &QueryAccounting,
) -> Result<SeriesReader<'_, CursorSource<'_, C>>, StorageError> {
    SeriesReader::new(
        CursorSource {
            cursor,
            bounds,
            account,
            next_at: Some(bounds.start_ms),
            exhausted: false,
        },
        bounds,
        account,
    )
}

fn seek<C: SampleCursor>(
    cursor: &mut ResourceOwner<C>,
    time_ms: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), StorageError> {
    account.provider_call();
    let result = cursor.value.seek(time_ms, control);
    cursor.lease.update(cursor.value.resources());
    result.map_err(|error| error.accounted(account))
}

fn next_page<'a, C: SampleCursor>(
    cursor: &'a mut ResourceOwner<C>,
    maximum: usize,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<SamplePage<'a>>, StorageError> {
    control.check()?;
    account.provider_call();
    let mut resources = cursor.value.resources();
    let result = cursor.value.next(control, &mut resources);
    cursor.lease.update(resources);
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

fn validate_reset_page(
    samples: PageSamples<'_>,
    bounds: TimeBounds,
    minimum: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), StorageError> {
    if !matches!(samples, PageSamples::Adapted(_)) {
        account.page(samples.len());
    }
    let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
    page_bytes(samples, account, &mut borrow)?;
    let mut stride = ControlStride::new(control);
    let mut previous = None;
    for index in 0..samples.len() {
        validate_walk_sample::<StorageError>(
            samples.sample(index),
            bounds,
            minimum,
            None,
            &mut previous,
            &mut stride,
            account,
        )?;
    }
    Ok(())
}

/// Replay the original matrix iterator's initial Reset and Seek on one ABI4 handle.
pub(crate) fn read_matrix<S: Series>(
    series: &S,
    physical: TimeBounds,
    lower_ms: i64,
    end_ms: i64,
    control: &Control,
    account: &QueryAccounting,
    visit: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    control.check()?;
    read_matrix_cursor(
        own_cursor(series, physical, control, account)?,
        physical,
        lower_ms,
        end_ms,
        control,
        account,
        visit,
    )
}

fn read_matrix_cursor<C: SampleCursor>(
    mut cursor: ResourceOwner<C>,
    physical: TimeBounds,
    lower_ms: i64,
    end_ms: i64,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    let maximum = cursor.value.max_page_samples();
    if maximum == 0 {
        return Err(StorageError::Invalid("zero cursor page size").into());
    }
    let mut bounds = physical;
    // At the minimum timestamp the buffered iterator can use its Reset point directly.
    if lower_ms != i64::MIN || lower_ms == end_ms || bounds.start_ms > bounds.end_ms {
        let first = match next_page(&mut cursor, maximum, control, account) {
            Ok(Some(page)) => {
                validate_reset_page(page.samples, physical, physical.start_ms, control, account)?;
                page.samples.sample(0).time_ms
            }
            Ok(None) => return control.check().map_err(Into::into),
            // A zero-width matrix returns before checking the Reset iterator error.
            Err(StorageError::Provider(_)) if lower_ms == end_ms => {
                return control.check().map_err(Into::into);
            }
            Err(error) => return Err(error.into()),
        };
        if lower_ms == end_ms {
            return control.check().map_err(Into::into);
        }
        control.check()?;
        seek(&mut cursor, lower_ms, control, account)?;
        bounds.start_ms = first.max(lower_ms);
        if bounds.start_ms > bounds.end_ms {
            if let Some(page) = next_page(&mut cursor, maximum, control, account)? {
                validate_reset_page(page.samples, physical, bounds.start_ms, control, account)?;
            }
            return control.check().map_err(Into::into);
        }
    }
    let mut reader = from_owner(cursor, bounds, account)?;
    let through = end_ms.clamp(bounds.start_ms, bounds.end_ms);
    let receive = |sample: SampleRef<'_>, _: i64| {
        if lower_ms < sample.time_ms && sample.time_ms <= end_ms {
            visit(sample)?;
        }
        Ok(())
    };
    if end_ms <= bounds.end_ms {
        reader.advance_to_endpoint(through, control, receive)?;
    } else {
        reader.advance_to(through, control, receive)?;
    }
    reader.release_through(through, control)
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
        position: usize,
        ended: bool,
        cancel_on_page: bool,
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
                position: 0,
                ended: false,
                cancel_on_page: false,
            }
        }
    }

    impl SampleCursor for StrictCursor {
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn max_page_samples(&self) -> usize {
            self.samples.len()
        }
        fn seek(&mut self, time: i64, _: &Control) -> Result<(), StorageError> {
            self.position = self.samples.partition_point(|s| s.time_ms < time);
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
                return Ok(None);
            }
            if self.cancel_on_page {
                control.cancellation.cancel();
            }
            let first = self.position;
            self.position = self.samples.len();
            Ok(Some(SamplePage {
                samples: PageSamples::Samples(&self.samples[first..]),
                resources: *resources,
            }))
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
        let result = reader.advance_to(5, &control, |_, _| panic!("cancelled page delivered"));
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
            .advance_to(5, &control, |s, _| {
                assert_eq!(s.time_ms, 0);
                Ok(())
            })
            .unwrap();
        reader
            .advance_to(10, &control, |_, _| panic!("empty tail"))
            .unwrap();
        reader
            .replay(
                TimeBounds {
                    start_ms: 8,
                    end_ms: 10,
                },
                &control,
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
            fn resources(&self) -> ProviderResources {
                self.cursor.resources()
            }
            fn max_page_samples(&self) -> usize {
                self.cursor.max_page_samples()
            }
            fn seek(&mut self, time: i64, control: &Control) -> Result<(), StorageError> {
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
            let result = read_matrix_cursor(
                ResourceOwner::new(cursor, resources, &account),
                TimeBounds {
                    start_ms: 1,
                    end_ms: 2,
                },
                0,
                end,
                &Control::default(),
                &account,
                |sample| {
                    assert!(failed_callback);
                    assert_eq!(sample.time_ms, 1);
                    Err(ExecutionError::Sink(b"sink fault".to_vec().into()))
                },
            );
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

impl<C: SampleCursor> SeriesSource for CursorSource<'_, C> {
    // The cursor lease observes each physical operation, including seeks and terminal errors.
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn exhausted(&self) -> bool {
        self.exhausted
    }
    fn max_page_samples(&self) -> usize {
        self.cursor.value.max_page_samples()
    }

    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        mut visit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.exhausted = false;
        if read == Read::Replay || self.next_at != Some(bounds.start_ms) {
            seek(&mut self.cursor, bounds.start_ms, control, self.account)?;
        }
        let maximum = self.cursor.value.max_page_samples();
        loop {
            let Some(page) = next_page(&mut self.cursor, maximum, control, self.account)? else {
                self.exhausted = true;
                // A later operation repositions this handle before reading after EOF.
                self.next_at = None;
                return Ok(());
            };
            let samples = page.samples;
            let last = samples.sample(samples.len() - 1).time_ms;
            if visit(Batch::Page(page)).is_break() {
                self.next_at = last.checked_add(1);
                return Ok(());
            }
            // At the end of the opening bounds, observe terminal provider errors as well as EOF.
            if last >= bounds.end_ms && bounds.end_ms < self.bounds.end_ms {
                self.next_at = if last == bounds.end_ms {
                    last.checked_add(1)
                } else {
                    None
                };
                return Ok(());
            }
        }
    }

    fn release_through(&mut self, _: i64, control: &Control) -> Result<(), ExecutionError> {
        // ABI4 owns its current page and has no separate release notification.
        control.check()?;
        Ok(())
    }
}
