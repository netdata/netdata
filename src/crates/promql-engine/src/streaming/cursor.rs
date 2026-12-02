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
    account.provider_call();
    let cursor = series
        .cursor(bounds, control)
        .map_err(|e| e.accounted(account))?;
    from_cursor(cursor, bounds, account)
}

fn from_cursor<C: SampleCursor>(
    cursor: C,
    bounds: TimeBounds,
    account: &QueryAccounting,
) -> Result<SeriesReader<'_, CursorSource<'_, C>>, StorageError> {
    let resources = cursor.resources();
    let cursor = ResourceOwner::new(cursor, resources, account);
    SeriesReader::new(
        CursorSource {
            cursor,
            bounds,
            account,
            next_at: Some(bounds.start_ms),
        },
        bounds,
        account,
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        accounting::EngineAccounting,
        evaluator::EvaluationError,
        value::{Sample, SampleValue},
    };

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
        let mut reader = from_cursor(
            cursor,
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
        let mut reader = from_cursor(
            StrictCursor::new(&[0]),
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
}

impl<C: SampleCursor> SeriesSource for CursorSource<'_, C> {
    // The cursor lease observes each physical operation, including seeks and terminal errors.
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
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
        if read == Read::Replay || self.next_at != Some(bounds.start_ms) {
            self.account.provider_call();
            let result = self.cursor.value.seek(bounds.start_ms, control);
            self.cursor.lease.update(self.cursor.value.resources());
            result.map_err(|e| e.accounted(self.account))?;
        }
        let maximum = self.cursor.value.max_page_samples();
        loop {
            control.check()?;
            self.account.provider_call();
            let mut resources = self.cursor.value.resources();
            let result = self.cursor.value.next(control, &mut resources);
            self.cursor.lease.update(resources);
            let Some(mut page) = result.map_err(|e| e.accounted(self.account))? else {
                // A later operation repositions this handle before reading after EOF.
                self.next_at = None;
                return Ok(());
            };
            if page.resources != resources {
                return Err(StorageError::Invalid("inconsistent page resource snapshot").into());
            }
            page.resources = ProviderResources::default();
            let samples = page.samples;
            if samples.is_empty() || samples.len() > maximum {
                return Err(StorageError::Invalid("invalid cursor page size").into());
            }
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
