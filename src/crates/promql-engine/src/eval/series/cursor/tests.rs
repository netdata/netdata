// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::testing::samples::{Sample, SampleValue};
use crate::{base::accounting::QueryAccounting, plan::rules::EvaluationError};
use std::cell::Cell;

#[cfg(target_pointer_width = "64")]
type AgentReader<'a> = SeriesReader<
    CursorSource<crate::storage::bounded::BoundedCursor<crate::agent::series::Cursor<'a>>>,
>;

#[test]
#[cfg(target_pointer_width = "64")]
fn a_reader_of_the_agent_has_464_bytes() {
    // The cursor of the crate remembers the last `until_ms` of a replay to check the next one.
    let checks = if cfg!(debug_assertions) { 8 } else { 0 };
    assert_eq!(std::mem::size_of::<AgentReader<'static>>(), 464 + checks);
}

struct StrictCursor {
    samples: Vec<Sample>,
    opening_end: i64,
    forward: usize,
    from: usize,
    to: Option<i64>,
    replay: usize,
    replay_first: i64,
    terminal_error: bool,
    ignore_endpoint: bool,
    decoded_forward: Option<usize>,
    decoded_replay: Option<usize>,
    forward_decodes: usize,
    replay_decodes: usize,
}

impl StrictCursor {
    fn new(times: &[i64], opening_end: i64) -> Self {
        Self {
            samples: times
                .iter()
                .map(|&time_ms| Sample {
                    time_ms,
                    start_time_ms: 0,
                    value: SampleValue::Float(1.0),
                })
                .collect(),
            opening_end,
            forward: 0,
            from: 0,
            to: None,
            replay: 0,
            replay_first: 0,
            terminal_error: false,
            ignore_endpoint: false,
            decoded_forward: None,
            decoded_replay: None,
            forward_decodes: 0,
            replay_decodes: 0,
        }
    }

    fn lower_bound(&self, time_ms: i64) -> usize {
        self.samples
            .partition_point(|sample| sample.time_ms < time_ms)
    }

    fn decode_forward(&mut self, index: usize) {
        if self.decoded_forward != Some(index) {
            self.decoded_forward = Some(index);
            self.forward_decodes += 1;
        }
    }

    fn decode_replay(&mut self, index: usize) {
        if self.decoded_replay != Some(index) {
            self.decoded_replay = Some(index);
            self.replay_decodes += 1;
        }
    }

    fn point(&self, index: usize) -> CursorNext<'_> {
        CursorNext::Point(Point {
            sample: self.samples[index].as_ref(),
            rollup_interval_s: 0,
        })
    }
}

impl VectorCursor for StrictCursor {
    fn next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        if self.forward == self.samples.len() {
            if self.terminal_error {
                return Err(StorageError::Provider(b"terminal fault".to_vec()));
            }
            return Ok(CursorNext::End);
        }
        if self.samples[self.forward].time_ms > self.opening_end {
            return Ok(CursorNext::End);
        }
        self.decode_forward(self.forward);
        if !self.ignore_endpoint && self.samples[self.forward].time_ms > until_ms {
            return Ok(CursorNext::BeforeNext);
        }
        let index = self.forward;
        self.forward += 1;
        self.to = Some(self.samples[index].time_ms);
        Ok(self.point(index))
    }

    fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        if from_ms <= self.samples[self.from].time_ms {
            return Ok(());
        }
        let target = self.lower_bound(from_ms);
        if self.to.is_none_or(|to| from_ms > to) {
            while self.forward < target {
                self.decode_forward(self.forward);
                self.forward += 1;
            }
            self.to = Some(from_ms);
        } else {
            self.replay = self.from;
            self.decoded_replay = None;
            while self.replay < target {
                self.decode_replay(self.replay);
                self.replay += 1;
            }
        }
        self.from = target;
        self.replay = target;
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        if first_ms < self.samples[self.from].time_ms {
            return Err(StorageError::Invalid("replay before retained lower bound"));
        }
        self.replay = self.from;
        self.replay_first = first_ms;
        self.decoded_replay = None;
        Ok(())
    }

    fn window_next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        let Some(to) = self.to else {
            return Ok(CursorNext::End);
        };
        while self.replay < self.samples.len()
            && self.samples[self.replay].time_ms < self.replay_first
        {
            self.decode_replay(self.replay);
            self.replay += 1;
        }
        if self.replay == self.samples.len() || self.samples[self.replay].time_ms > to {
            return Ok(CursorNext::End);
        }
        self.decode_replay(self.replay);
        if self.samples[self.replay].time_ms > until_ms {
            return Ok(CursorNext::End);
        }
        let index = self.replay;
        self.replay += 1;
        Ok(self.point(index))
    }
}

#[test]
fn matrix_arithmetic_replays_stop_at_an_exact_stale_endpoint() {
    let control = Control::default();
    let account = QueryAccounting::default();
    let mut cursor = StrictCursor::new(&[1, 2, 3], 3);
    cursor.samples[2].value =
        SampleValue::Float(f64::from_bits(crate::model::value::STALE_NAN_BITS));
    cursor.terminal_error = true;
    let mut reader = prime_matrix(
        cursor,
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
    let row = Row::new(&control, &account);
    for read in [Read::Forward, Read::Replay, Read::Replay] {
        let mut observed = Vec::new();
        reader
            .visit(read, &row, |sample| {
                observed.push((sample.time_ms, sample.value.is_stale()));
                Ok(())
            })
            .unwrap();
        assert_eq!(observed, [(2, false), (3, true)]);
    }
    reader.release(&row).unwrap();
}

#[test]
fn forward_visit_rejects_repeated_times_and_preserves_visitor_error_order() {
    let account = QueryAccounting::default();
    let control = Control::default();
    for (second, fail, expected, released) in [
        (1, false, "sample outside cursor bounds", None),
        (3, false, "forward time outside stream bounds", Some(3)),
        (3, true, "visitor failed", Some(1)),
    ] {
        let mut cursor = StrictCursor::new(&[1, second], 7);
        cursor.ignore_endpoint = true;
        let mut reader = SeriesReader::new(
            CursorSource::new(cursor),
            TimeBounds {
                start_ms: 1,
                end_ms: 7,
            },
        )
        .unwrap();
        let mut row = Row::new(&control, &account);
        let mut seen = Vec::new();
        let result = reader.visit_until(2, &mut row, |sample, _| {
            seen.push(sample.time_ms);
            if fail && sample.time_ms == 3 {
                return Err(StorageError::Invalid("visitor failed").into());
            }
            // Releasing through 1 would advance this cursor to the first
            // timestamp >= 2, skipping both copies of 1 in the duplicate case.
            Ok((second != 1).then_some(sample.time_ms))
        });
        assert!(matches!(
            result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Invalid(message)))) if message == expected
        ));
        // A successor within the opening is visited before the backwards
        // request is rejected. A duplicate never reaches the visitor.
        assert_eq!(seen, if second == 1 { vec![1] } else { vec![1, 3] });
        assert_eq!(reader.released_through(), released);
    }
}

#[test]
fn forward_visit_releases_only_the_consumed_prefix_and_stops_at_the_endpoint() {
    let account = QueryAccounting::default();
    let control = Control::default();
    let mut cursor = StrictCursor::new(&[1, 3, 5, 7], 7);
    cursor.terminal_error = true;
    let mut reader = SeriesReader::new(
        CursorSource::new(cursor),
        TimeBounds {
            start_ms: 1,
            end_ms: 7,
        },
    )
    .unwrap();
    let mut row = Row::new(&control, &account);
    let mut received = Vec::new();
    reader
        .visit_until(5, &mut row, |sample, _| {
            received.push(sample.time_ms);
            // Retain the current member until the next member replaces it.
            Ok((sample.time_ms > 1).then_some(sample.time_ms - 2))
        })
        .unwrap();
    assert_eq!(received, [1, 3, 5]);
    let source = &reader.source.as_ref().unwrap().cursor;
    assert_eq!(
        (source.from, source.forward, source.forward_decodes),
        (2, 3, 3)
    );
    reader
        .visit_until(7, &mut row, |sample, _| {
            received.push(sample.time_ms);
            Ok(Some(sample.time_ms))
        })
        .unwrap();
    assert_eq!(received, [1, 3, 5, 7]);
    let source = &reader.source.as_ref().unwrap().cursor;
    assert_eq!(
        (source.from, source.forward, source.forward_decodes),
        (4, 4, 4)
    );
    // An exact hit needs no EOF proof. A separate terminal probe still sees its fault.
    assert!(matches!(
        reader.next_until(7, &mut row),
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(ref message)))) if &message[..] == b"terminal fault"
    ));
}

#[test]
fn bounded_reads_keep_the_successor_and_never_decode_it_twice() {
    let account = QueryAccounting::default();
    let control = Control::default();
    let mut cursor = StrictCursor::new(&[1, 3, 7, 9, 11, 13, 16], 17);
    cursor.terminal_error = true;
    let mut reader = SeriesReader::new(
        CursorSource::new(cursor),
        TimeBounds {
            start_ms: 0,
            end_ms: 17,
        },
    )
    .unwrap();
    let mut received = Vec::new();
    // Each delivered point is decoded once; an endpoint that needs no successor decodes nothing.
    for (tick, forward_decodes) in [(2, 2), (6, 3), (9, 4)] {
        let endpoint = reader
            .advance_to_endpoint(tick, &control, &account, |sample, _| {
                received.push(sample.time_ms);
                Ok(())
            })
            .unwrap();
        // A disk cursor keeps its successor C-owned, so no endpoint successor is exposed.
        assert_eq!(endpoint.next_sample_ms, None);
        let source = &reader.source.as_ref().expect("open reader").cursor;
        assert_eq!(source.forward_decodes, forward_decodes);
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
            |sample, _| {
                received.push(sample.time_ms);
                Ok(())
            },
        )
        .unwrap();
    assert_eq!(received, [3, 7]);
    let before_replay = reader
        .source
        .as_ref()
        .expect("open reader")
        .cursor
        .replay_decodes;
    received.clear();
    reader
        .advance_to(16, &control, &account, |sample, _| {
            received.push(sample.time_ms);
            Ok(())
        })
        .unwrap();
    assert_eq!(received, [11, 13, 16]);
    let source = &reader.source.as_ref().expect("open reader").cursor;
    assert_eq!(source.replay_decodes, before_replay);
    assert_eq!(source.forward_decodes, 7);
    let failure = reader.advance_to(17, &control, &account, |_, _| {
        panic!("past the last sample")
    });
    assert!(
        matches!(failure, Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(ref message)))) if &message[..] == b"terminal fault")
    );
}

#[test]
fn replay_never_moves_or_decodes_the_forward_position() {
    let account = QueryAccounting::default();
    let control = Control::default();
    let cursor = StrictCursor::new(&[1, 3, 7, 9], 11);
    let mut reader = SeriesReader::new(
        CursorSource::new(cursor),
        TimeBounds {
            start_ms: 0,
            end_ms: 11,
        },
    )
    .unwrap();
    reader
        .advance_to(3, &control, &account, |_, _| Ok(()))
        .unwrap();
    for _ in 0..2 {
        let mut replayed = Vec::new();
        reader
            .replay(
                TimeBounds {
                    start_ms: 1,
                    end_ms: 3,
                },
                &control,
                &account,
                |sample, _| {
                    replayed.push(sample.time_ms);
                    Ok(())
                },
            )
            .unwrap();
        assert_eq!(replayed, [1, 3]);
    }
    let source = &reader.source.as_ref().expect("open reader").cursor;
    let (forward, forward_decodes, replay_decodes) = (
        source.forward,
        source.forward_decodes,
        source.replay_decodes,
    );
    let mut received = Vec::new();
    reader
        .advance_to(9, &control, &account, |sample, _| {
            received.push(sample.time_ms);
            Ok(())
        })
        .unwrap();
    assert_eq!(received, [7, 9]);
    let source = &reader.source.as_ref().expect("open reader").cursor;
    assert!(source.forward > forward);
    assert!(source.forward_decodes > forward_decodes);
    assert_eq!(source.replay_decodes, replay_decodes);
}

#[test]
fn a_terminal_cursor_can_still_certify_later_empty_intervals() {
    let account = QueryAccounting::default();
    let control = Control::default();
    let mut reader = SeriesReader::new(
        CursorSource::new(StrictCursor::new(&[0], 10)),
        TimeBounds {
            start_ms: 0,
            end_ms: 10,
        },
    )
    .unwrap();
    reader
        .advance_to(5, &control, &account, |sample, _| {
            assert_eq!(sample.time_ms, 0);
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
}

#[test]
fn matrix_reset_errors_precede_replay_start_errors_and_release_the_cursor() {
    struct MatrixCursor<'a> {
        cursor: StrictCursor,
        reset_fails: bool,
        window_fails: bool,
        window_called: &'a Cell<bool>,
        closed: &'a Cell<bool>,
    }

    impl VectorCursor for MatrixCursor<'_> {
        fn next(&mut self, until_ms: i64, row: &mut Row) -> Result<CursorNext<'_>, StorageError> {
            if self.reset_fails {
                return Err(StorageError::Provider(b"reset fault".to_vec()));
            }
            self.cursor.next(until_ms, row)
        }

        fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), StorageError> {
            self.cursor.release(from_ms, row)
        }

        fn window(&mut self, first_ms: i64, row: &mut Row) -> Result<(), StorageError> {
            assert_eq!(first_ms, 1);
            // Replay may be re-armed by the consumer; the first start must not move forward state.
            self.window_called.set(true);
            if self.window_fails {
                return Err(StorageError::Provider(b"seek fault".to_vec()));
            }
            self.cursor.window(first_ms, row)
        }

        fn window_next(
            &mut self,
            until_ms: i64,
            row: &mut Row,
        ) -> Result<CursorNext<'_>, StorageError> {
            self.cursor.window_next(until_ms, row)
        }
    }

    impl Drop for MatrixCursor<'_> {
        fn drop(&mut self) {
            self.closed.set(true);
        }
    }

    for (reset_fails, window_fails, end, failed_callback, expected, did_window) in [
        (true, true, 2, false, Some(b"reset fault".as_slice()), false),
        (false, true, 2, false, Some(b"seek fault".as_slice()), true),
        (true, true, 0, false, None, false),
        (false, false, 2, true, Some(b"sink fault".as_slice()), true),
    ] {
        let account = QueryAccounting::default();
        let window_called = Cell::new(false);
        let closed = Cell::new(false);
        let cursor = MatrixCursor {
            cursor: StrictCursor::new(&[1, 2], 2),
            reset_fails,
            window_fails,
            window_called: &window_called,
            closed: &closed,
        };
        let result = prime_matrix(
            cursor,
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
                let row = Row::new(&control, &account);
                stream.consume(&row, |sample| {
                    assert!(failed_callback);
                    assert_eq!(sample.time_ms, 1);
                    Err(ExecutionError::Sink(b"sink fault".to_vec()))
                })?;
            }
            Ok(())
        });
        let observed = match &result {
            Ok(()) => None,
            Err(ExecutionError::Sink(bytes)) if failed_callback => Some(&bytes[..]),
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                bytes,
            )))) => Some(&bytes[..]),
            outcome => panic!("unexpected matrix reader outcome: {outcome:?}"),
        };
        assert_eq!(observed, expected);
        assert_eq!(window_called.get(), did_window);
        assert!(closed.get());
    }
}
