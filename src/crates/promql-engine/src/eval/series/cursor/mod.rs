// SPDX-License-Identifier: GPL-3.0-or-later
//! Bounded-point adapter for C-owned disk vectors.
use super::*;
use crate::{
    base::statistics::weight,
    model::value::SampleValueRef,
    storage::{CursorNext, Series, VectorCursor},
};

type OwnedCursor<C> = ResourceOwner<C, <C as VectorCursor>::Owner>;

pub(crate) struct CursorSource<C: VectorCursor> {
    cursor: OwnedCursor<C>,
    exhausted: bool,
}

/// Open one C-owned cursor for this use of the series.
pub(crate) fn open_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<SeriesReader<CursorSource<S::Vector<'a>>>, StorageError> {
    control.check_now()?;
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
    account: &'a QueryAccounting,
) -> Result<OwnedCursor<S::Vector<'a>>, StorageError> {
    account.provider_call();
    let cursor = series
        .vector_cursor(bounds, control)
        .map_err(|e| e.accounted(account))?;
    let resources = cursor.resources();
    Ok(ResourceOwner::with_policy(cursor, resources, account))
}

fn from_owner<C: VectorCursor>(
    cursor: OwnedCursor<C>,
    bounds: TimeBounds,
    account: &QueryAccounting,
) -> Result<SeriesReader<CursorSource<C>>, StorageError> {
    SeriesReader::new(
        CursorSource {
            cursor,
            exhausted: false,
        },
        bounds,
        account,
    )
}

fn from_position<C: VectorCursor>(
    cursor: OwnedCursor<C>,
    bounds: TimeBounds,
    scanned_to: Option<i64>,
    released_through: Option<i64>,
    account: &QueryAccounting,
) -> Result<SeriesReader<CursorSource<C>>, StorageError> {
    SeriesReader::at_position(
        CursorSource {
            cursor,
            exhausted: false,
        },
        bounds,
        scanned_to,
        released_through,
        account,
    )
}

fn next_raw<'a, C: VectorCursor>(
    cursor: &'a mut OwnedCursor<C>,
    until_ms: i64,
    row: &mut Row<'_>,
) -> Result<CursorNext<'a>, StorageError> {
    row.provider_call();
    cursor
        .value
        .next_with(until_ms, row)
        .map_err(|error| error.accounted(row.account))
}

fn release_raw<C: VectorCursor>(
    cursor: &mut OwnedCursor<C>,
    from_ms: i64,
    row: &mut Row,
) -> Result<(), StorageError> {
    row.account.provider_call();
    cursor
        .value
        .release_with(from_ms, row)
        .map_err(|error| error.accounted(row.account))
}

fn window_raw<C: VectorCursor>(
    cursor: &mut OwnedCursor<C>,
    first_ms: i64,
    row: &mut Row,
) -> Result<(), StorageError> {
    row.account.provider_call();
    cursor
        .value
        .window_with(first_ms, row)
        .map_err(|error| error.accounted(row.account))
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
    primed: bool,
    primed_float: Option<(f64, i64)>,
    initial_read: Option<u64>,
}

impl<S: SeriesSource> MatrixStream<S> {
    pub(crate) fn new(stream: SeriesReader<S>, lower_ms: i64, end_ms: i64) -> Self {
        Self {
            stream,
            lower_ms,
            end_ms,
            statistics_only: false,
            primed: false,
            primed_float: None,
            initial_read: None,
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

    fn visit_observed(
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
            let mut decoder = self
                .statistics_only
                .then(crate::histogram::stats::StatisticsDecoder::default);
            let lower_ms = self.lower_ms;
            let end_ms = self.end_ms;
            let Some(first) = self.stream.keep_from() else {
                return Ok(());
            };
            self.stream
                .window(first.max(bounds.start_ms), &mut vector_row, &mut |point| {
                    let sample = point.sample;
                    if sample.time_ms > end_ms {
                        return Ok(ControlFlow::Break(()));
                    }
                    let projected = if let Some(decoder) = &mut decoder {
                        Some(decoder.next_with(
                            sample.value,
                            crate::histogram::work::HistogramWork::streaming(row),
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
                let value =
                    crate::eval::matrix_reader::window_value(sample.value, sample.time_ms, end);
                consume(index, SampleRef { value, ..sample })?;
                index += 1;
            }
            Ok(())
        })
    }

    pub(crate) fn visit_consuming(
        &mut self,
        row: &Row,
        consume: impl FnMut(SampleRef<'_>) -> Result<bool, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.visit_eager(row, false, false, false, consume)
    }

    pub(crate) fn visit_consuming_members(
        &mut self,
        row: &Row,
        preserve_end_probe: bool,
        mut consume: impl FnMut(SampleRef<'_>) -> bool,
    ) -> Result<(), ExecutionError> {
        let end = self.end_ms;
        let mut release = true;
        self.visit_eager(row, true, preserve_end_probe, false, |sample| {
            if !sample.value.is_stale() {
                let value =
                    crate::eval::matrix_reader::window_value(sample.value, sample.time_ms, end);
                release = consume(SampleRef { value, ..sample });
            }
            Ok(release)
        })
    }

    pub(crate) fn visit_after_consuming_prime(
        &mut self,
        row: &Row,
        mut consume: impl FnMut(SampleRef<'_>),
    ) -> Result<(), ExecutionError> {
        self.visit_eager(row, false, true, true, |sample| {
            consume(sample);
            Ok(true)
        })
    }

    fn visit_eager(
        &mut self,
        row: &Row,
        use_primed_float: bool,
        preserve_end_probe: bool,
        prime_consumed: bool,
        mut consume: impl FnMut(SampleRef<'_>) -> Result<bool, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        debug_assert!(!self.statistics_only);
        let bounds = self.stream.bounds();
        let through = self.end_ms.clamp(bounds.start_ms, bounds.end_ms);
        let mut vector_row = Row::new(row.control, row.account);
        let mut member = |sample: SampleRef<'_>| {
            // The prime observer also decides membership. Its decoder sees the
            // retained lower endpoint even though the window excludes that point.
            if (self.lower_ms < sample.time_ms || prime_consumed && sample.time_ms == self.lower_ms)
                && sample.time_ms <= self.end_ms
            {
                consume(sample)
            } else {
                Ok(true)
            }
        };
        let outcome = (|| {
            let mut release_after_probe = None;
            if self.primed {
                // The initial reset has already delivered its point to the provider.
                // Recover just that point before resuming the forward cursor.
                self.primed = false;
                let first = bounds.start_ms;
                let before_prime = self.stream.scanned_to();
                self.stream.set_scanned_to(Some(first));
                let release = if prime_consumed {
                    true
                } else if use_primed_float
                    && let Some((value, start_time_ms)) = self.primed_float.take()
                {
                    member(SampleRef {
                        time_ms: first,
                        start_time_ms,
                        value: SampleValueRef::Float(value),
                    })?
                } else {
                    let mut consumed = None;
                    self.stream
                        .window_row(first, first, &mut vector_row, &mut |point| {
                            consumed = Some(member(point.sample)?);
                            Ok(ControlFlow::Break(()))
                        })?;
                    consumed.ok_or(StorageError::Invalid(
                        "provider replay omitted primed point",
                    ))?
                };
                if preserve_end_probe && first == through {
                    self.stream.set_scanned_to(before_prime);
                    release_after_probe = release.then_some(first);
                } else if release {
                    self.stream.release_inclusive_row(first, &mut vector_row)?;
                }
            }
            while self.stream.scanned_to() != Some(through) {
                let Some(point) = self.stream.next_until(through, &mut vector_row)? else {
                    break;
                };
                let time = point.sample.time_ms;
                if member(point.sample)? {
                    self.stream.release_inclusive_row(time, &mut vector_row)?;
                }
            }
            if let Some(first) = release_after_probe {
                self.stream.release_inclusive_row(first, &mut vector_row)?;
            }
            Ok(())
        })();
        row.absorb(&vector_row);
        outcome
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

    pub(crate) fn into_reader(self) -> SeriesReader<S> {
        self.stream
    }

    pub(crate) fn close(&mut self, row: &Row) -> Result<(), ExecutionError> {
        self.stream.close(row)
    }

    pub(crate) fn release(mut self, row: &Row) -> Result<(), ExecutionError> {
        self.close(row)
    }

    #[cfg(test)]
    fn consume(
        mut self,
        row: &Row,
        consume: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.visit(Read::Forward, row, consume)?;
        self.release(row)
    }
}

/// Prime the original matrix iterator's initial reset on one bounded-point handle.
pub(crate) fn open_matrix<'a, S: Series>(
    series: &'a S,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<Option<MatrixStream<CursorSource<S::Vector<'a>>>>, ExecutionError> {
    open_matrix_observed(series, physical, interval, control, account, |_, _| Ok(()))
}

pub(crate) fn open_matrix_observed<'a, S: Series>(
    series: &'a S,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &'a QueryAccounting,
    initial: impl FnMut(SampleRef<'_>, &Row) -> Result<(), ExecutionError>,
) -> Result<Option<MatrixStream<CursorSource<S::Vector<'a>>>>, ExecutionError> {
    control.check_now()?;
    prime_matrix_observed(
        own_cursor(series, physical, control, account)?,
        physical,
        interval,
        control,
        account,
        initial,
    )
}

/// Project the observed prime and its successors in one decoder epoch. Lower
/// edge points may affect inferred reset hints without becoming members.
pub(crate) fn visit_extended_once<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    interval: MatrixInterval,
    statistics_only: bool,
    row: &Row<'a>,
    mut consume: impl FnMut(SampleRef<'_>, &Row) -> Result<(), StorageError>,
) -> Result<Option<MatrixStream<CursorSource<S::Vector<'a>>>>, ExecutionError> {
    let mut decoder = statistics_only.then(crate::histogram::stats::StatisticsDecoder::default);
    let mut failure = None;
    let mut receive = |sample: SampleRef<'_>, row: &Row| {
        if failure.is_some() || sample.time_ms > interval.end_ms {
            return;
        }
        failure = (|| {
            let projected = decoder
                .as_mut()
                .map(|decoder| {
                    decoder.next_with(
                        sample.value,
                        crate::histogram::work::HistogramWork::streaming(row),
                    )
                })
                .transpose()?;
            if sample.time_ms > interval.lower_ms && !sample.value.is_stale() {
                let value = projected
                    .as_ref()
                    .map_or(sample.value, |(value, _)| value.as_ref());
                let value = crate::eval::matrix_reader::window_value(
                    value,
                    sample.time_ms,
                    interval.end_ms,
                );
                consume(SampleRef { value, ..sample }, row)?;
            }
            Ok::<_, StorageError>(())
        })()
        .err();
    };
    let Some(mut reader) = open_matrix_observed(
        series,
        bounds,
        interval,
        row.control,
        row.account,
        |sample, row| {
            receive(sample, row);
            Ok(())
        },
    )?
    else {
        return Ok(None);
    };
    reader.visit_after_consuming_prime(row, |sample| receive(sample, row))?;
    if let Some(error) = failure {
        return Err(error.into());
    }
    Ok(Some(reader))
}

/// Reads a matrix window and counts its samples without keeping it. `widened`, the wider interval
/// of an anchored or smoothed selector that holds `interval` (with true for smoothed), is read as
/// well: it reports whether it holds a histogram sample, and the count is then that of the extended
/// matrix, as the main route emits it (`ExtendedPoints`; Go's matrixSelector, engine.go 2934-2941).
pub(crate) fn discard_matrix<S: Series>(
    series: &S,
    physical: TimeBounds,
    interval: MatrixInterval,
    widened: Option<(MatrixInterval, bool)>,
    statistics: bool,
    row: &mut Row,
) -> Result<(u64, bool), ExecutionError> {
    let read = widened.map_or(interval, |(wide, _)| wide);
    debug_assert!(read.lower_ms <= interval.lower_ms && interval.end_ms <= read.end_ms);
    let mut decoder = statistics.then(crate::histogram::stats::StatisticsDecoder::default);
    let mut extended = widened.map(|(_, smoothed)| {
        crate::functions::range::extended::ExtendedPoints::new(
            interval.lower_ms,
            interval.end_ms,
            smoothed,
        )
    });
    let mut units = 0;
    let mut histogram = false;
    // Priming may leave its first point available on the forward cursor.
    let mut visited = None;
    let mut visit = |point: SampleRef<'_>| -> Result<(), ExecutionError> {
        if point.time_ms > read.end_ms || visited == Some(point.time_ms) {
            return Ok(());
        }
        visited = Some(point.time_ms);
        // Go keeps the histogram slice of a window that met a histogram, also a stale one
        // (engine.go 3067-3077, 3121-3133).
        histogram |= widened.is_some()
            && point.time_ms > read.lower_ms
            && !matches!(point.value, SampleValueRef::Float(_));
        if let Some(extended) = extended.as_mut()
            && point.time_ms > read.lower_ms
        {
            // As the main route reads an extended matrix (operators/matrix.rs, ExtendedMatrix::visit).
            if !point.value.is_stale() {
                let value = crate::eval::matrix_reader::window_value(
                    point.value,
                    point.time_ms,
                    read.end_ms,
                );
                row.samples_read(weight(value));
            }
            extended.receive(point);
        }
        if point.time_ms > interval.end_ms {
            return Ok(());
        }
        let header = decoder
            .as_mut()
            .map(|decoder| {
                decoder.next_with(
                    point.value,
                    crate::histogram::work::HistogramWork::streaming(row),
                )
            })
            .transpose()?;
        if extended.is_none() && point.time_ms > interval.lower_ms && !point.value.is_stale() {
            let value = header
                .as_ref()
                .map_or(point.value, |(value, _)| value.as_ref());
            let projected =
                crate::eval::matrix_reader::window_value(value, point.time_ms, interval.end_ms);
            let weight = weight(projected);
            row.samples_read(weight);
            crate::base::statistics::add_units(&mut units, weight, row.account);
        }
        Ok(())
    };
    let cursor = own_cursor(series, physical, row.control, row.account)?;
    if let Some(mut matrix) = prime_matrix_observed(
        cursor,
        physical,
        read,
        row.control,
        row.account,
        |point, _| visit(point),
    )? {
        let mut traversal = Row::new(row.control, row.account);
        let through = read.end_ms.min(physical.end_ms);
        while matrix.stream.scanned_to().is_none_or(|t| t < through) {
            let Some(point) = matrix.stream.next_until(through, &mut traversal)? else {
                break;
            };
            let time = point.sample.time_ms;
            visit(point.sample)?;
            matrix.stream.release_inclusive_row(time, &mut traversal)?;
        }
        row.absorb(&traversal);
        matrix.release(row)?;
    }
    if let Some(extended) = extended {
        units = extended.count();
    }
    Ok((units, histogram))
}

/// Matrix readers observe the initial reset before their forward walk.
pub(crate) fn open_window_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    initial_matrix: MatrixInterval,
    statistics_only: bool,
    control: &Control,
    account: &'a QueryAccounting,
    initial: impl FnMut(SampleRef<'_>, &Row) -> Result<(), ExecutionError>,
) -> Result<Option<SeriesReader<CursorSource<S::Vector<'a>>>>, ExecutionError> {
    control.check_now()?;
    let cursor = own_cursor(series, bounds, control, account)?;
    let reader = prime_matrix_observed(cursor, bounds, initial_matrix, control, account, initial)?;
    Ok(reader.map(|matrix| {
        if let Some(initial) = matrix.initial_read {
            // A float retains its one unit. A projected histogram contributes its header.
            let weight = if statistics_only {
                initial.min(crate::base::statistics::histogram_header_weight())
            } else {
                initial
            };
            account.samples_read(weight);
        }
        matrix.stream
    }))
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
        let mut visit = visit;
        let mut failure = None;
        reader.visit_consuming(row, |sample| {
            if !sample.value.is_stale() {
                let value =
                    crate::eval::matrix_reader::window_value(sample.value, sample.time_ms, end_ms);
                row.samples_read(weight(value));
            }
            if failure.is_none() {
                failure = visit(sample).err();
            }
            Ok(true)
        })?;
        reader.release(row)?;
        if let Some(error) = failure {
            return Err(error);
        }
    }
    Ok(())
}

#[cfg(test)]
fn prime_matrix<C: VectorCursor>(
    cursor: OwnedCursor<C>,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<MatrixStream<CursorSource<C>>>, ExecutionError> {
    prime_matrix_observed(cursor, physical, interval, control, account, |_, _| Ok(()))
}

fn prime_matrix_observed<C: VectorCursor>(
    mut cursor: OwnedCursor<C>,
    physical: TimeBounds,
    interval: MatrixInterval,
    control: &Control,
    account: &QueryAccounting,
    mut initial: impl FnMut(SampleRef<'_>, &Row) -> Result<(), ExecutionError>,
) -> Result<Option<MatrixStream<CursorSource<C>>>, ExecutionError> {
    let MatrixInterval {
        lower_ms,
        end_ms,
        seek_ms,
    } = interval;
    let mut row = Row::new(control, account);
    let mut bounds = physical;
    let mut scanned_to = None;
    let mut released_through = None;
    let mut initial_read = None;
    let mut primed = false;
    let mut primed_float = None;
    if seek_ms != i64::MIN || lower_ms == end_ms || bounds.start_ms > bounds.end_ms {
        let first = match next_raw(&mut cursor, physical.end_ms, &mut row) {
            Ok(CursorNext::Point(point)) => {
                let time_ms = point.sample.time_ms;
                validate_stream_sample(time_ms, physical, None, &row)?;
                if let SampleValueRef::Float(value) = point.sample.value {
                    primed_float = Some((value, point.sample.start_time_ms));
                }
                if time_ms >= seek_ms && lower_ms != end_ms {
                    initial(point.sample, &row)?;
                }
                if time_ms >= seek_ms
                    && lower_ms < time_ms
                    && time_ms <= end_ms
                    && !point.sample.value.is_stale()
                {
                    let value = crate::eval::matrix_reader::window_value(
                        point.sample.value,
                        time_ms,
                        end_ms,
                    );
                    initial_read = Some(weight(value));
                }
                time_ms
            }
            Ok(CursorNext::End) => return control.check().map(|()| None).map_err(Into::into),
            Ok(CursorNext::BeforeNext) => {
                return Err(StorageError::Invalid("missing terminal matrix reset").into());
            }
            Err(StorageError::Provider(_)) if lower_ms == end_ms => {
                return control.check().map(|()| None).map_err(Into::into);
            }
            Err(error) => return Err(error.into()),
        };
        if lower_ms == end_ms {
            return control.check().map(|()| None).map_err(Into::into);
        }
        control.check()?;
        bounds.start_ms = first.max(seek_ms);
        if bounds.start_ms > bounds.end_ms {
            while let Ok(CursorNext::Point(_)) = next_raw(&mut cursor, physical.end_ms, &mut row) {}
            return control.check().map(|()| None).map_err(Into::into);
        }
        if seek_ms > first {
            release_raw(&mut cursor, seek_ms, &mut row)?;
            scanned_to = seek_ms.checked_sub(1);
            released_through = scanned_to;
        } else {
            // Keep the first point replayable without publishing it before its evaluation tick.
            window_raw(&mut cursor, bounds.start_ms, &mut row)?;
            scanned_to = first.checked_sub(1);
            primed = true;
        }
    }
    let mut result = MatrixStream::new(
        from_position(cursor, bounds, scanned_to, released_through, account)?,
        lower_ms,
        end_ms,
    );
    result.initial_read = initial_read;
    result.primed = primed;
    if primed {
        result.primed_float = primed_float;
    }
    Ok(Some(result))
}

impl<C: VectorCursor> CursorSource<C> {
    fn sync_resources(&mut self) {
        let resources = self.cursor.value.resources();
        self.cursor.lease.update(resources);
    }

    #[inline(always)]
    fn pull(&mut self, bounds: TimeBounds, row: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        let next = self.cursor.value.next_with(bounds.end_ms, row);
        if matches!(next, Ok(CursorNext::End)) {
            self.exhausted = true;
        }
        next
    }
}

impl<C: VectorCursor> SeriesSource for CursorSource<C> {
    type Owner = crate::storage::SelfAccounting;

    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }

    fn sync_resources(&mut self) {
        CursorSource::sync_resources(self);
    }

    fn exhausted(&self) -> bool {
        self.exhausted
    }

    #[inline(always)]
    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        self.pull(bounds, row)
            .map_err(|error| error.accounted(row.account).into())
    }

    #[inline(always)]
    fn map_next_point<'a, T>(
        &'a mut self,
        bounds: TimeBounds,
        row: &mut Row,
        map: impl FnOnce(&CursorNext<'a>, &Row) -> T,
    ) -> Result<T, ExecutionError> {
        match self.pull(bounds, row) {
            Ok(ref next) => Ok(map(next, row)),
            Err(error) => Err(error.accounted(row.account).into()),
        }
    }

    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        if C::SNAPSHOT_BEFORE_RELEASE {
            self.sync_resources();
        }
        row.provider_call();
        let result = self
            .cursor
            .value
            .release_with(from_ms, row)
            .map_err(|error| error.accounted(row.account));
        if C::SNAPSHOT_BEFORE_RELEASE {
            self.sync_resources();
        }
        result.map_err(Into::into)
    }

    fn window(&mut self, first_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        row.account.provider_call();
        self.cursor
            .value
            .window_with(first_ms, row)
            .map_err(|error| error.accounted(row.account))?;
        Ok(())
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        row.provider_call();
        let next = self
            .cursor
            .value
            .window_next_with(until_ms, row)
            .map_err(|error| error.accounted(row.account))?;
        Ok(next)
    }
}

#[cfg(test)]
mod tests;
