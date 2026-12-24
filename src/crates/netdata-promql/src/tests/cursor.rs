// SPDX-License-Identifier: GPL-3.0-or-later
//! The samples of a series, as the engine reads them.
use super::{query::*, request::request};
use crate::agent::{Reading, store::Query};
use netdata_agent::{ReadCause, ReadError, fake::Fake};
use netdata_promql_engine::{
    base::accounting::QueryAccounting,
    model::value::STALE_NAN_BITS,
    storage::{
        CursorNext, Interrupted, QueryProvider, Row, SampleValueRef, Series, SeriesSelection,
        StorageError, TimeBounds, VectorCursor,
    },
    testing::helper_api::{releasing, row},
};
use std::sync::atomic::{AtomicBool, Ordering};

const GAPS: [(i64, Option<f64>); 6] = [
    (1, Some(1.5)),
    (2, None),
    (3, None),
    (4, Some(4.0)),
    (5, None),
    (6, Some(6.0)),
];

/// One metric, `m`.
fn agent(samples: &[(i64, Option<f64>)]) -> Fake {
    let fake = Fake::start();
    let chart = fake.host("guid").context("m").instance("i");
    chart.metric("d").set_samples(samples);
    fake
}

/// Reads the only series. `work` also gets the query and the flag that stops it.
fn read<R>(
    fake: &Fake,
    reading: Reading,
    bounds: TimeBounds,
    work: impl FnOnce((&Query<'_>, &AtomicBool), &mut dyn VectorCursor, &mut Row) -> R,
) -> R {
    request(fake, "", |request| {
        let control = request.control();
        request.query(reading, ALL_TIME, |query| {
            let selector = selector("m");
            let select = selector.request(ALL_TIME);
            let mut selection = query.select(select, &control).unwrap();
            let series = selection.next(&control).unwrap().unwrap();
            let mut cursor = series.vector_cursor(bounds, &control).unwrap();
            let account = QueryAccounting::default();
            let mut row = row(&control, &account);
            work((query, request.stop), &mut cursor, &mut row)
        })
    })
}

/// A sample as `4=4`, a gap as `5=stale`.
fn show(next: CursorNext<'_>) -> String {
    match next {
        CursorNext::End => "end".into(),
        CursorNext::BeforeNext => "later".into(),
        CursorNext::Point(point) => {
            assert_eq!(point.start_time_ms, 0);
            let SampleValueRef::Float(value) = point.value else {
                panic!("no float");
            };
            assert_eq!(point.time_ms % 1000, 0);
            let second = point.time_ms / 1000;
            if value.to_bits() == STALE_NAN_BITS {
                format!("{second}=stale")
            } else {
                format!("{second}={value}")
            }
        }
    }
}

#[test]
fn a_gap_is_a_stale_marker() {
    let fake = agent(&GAPS);
    read(&fake, COUNTING, ALL_TIME, |_, cursor, row| {
        let mut next = |until_ms| show(cursor.next(until_ms, row).unwrap());
        assert_eq!(next(999), "later");
        assert_eq!([next(1000), next(1000)], ["1=1.5", "later"]);
        assert_eq!(
            [next(9000), next(9000), next(9000)],
            ["2=stale", "3=stale", "4=4"]
        );
        assert_eq!(
            [next(9000), next(9000), next(9000)],
            ["5=stale", "6=6", "end"]
        );
    });
}

#[test]
fn a_cursor_reads_only_its_own_time() {
    let fake = agent(&GAPS);
    let bounds = TimeBounds {
        start_ms: 3001,
        end_ms: 5999,
    };
    read(&fake, COUNTING, bounds, |_, cursor, row| {
        let mut next = || show(cursor.next(9000, row).unwrap());
        assert_eq!([next(), next(), next()], ["4=4", "5=stale", "end"]);
    });
}

/// Without a replay a gap says something only at the end of a step.
#[test]
fn a_reader_that_reads_nothing_again_does_not_see_the_gaps_before_its_step() {
    let fake = agent(&GAPS);
    read(&fake, COUNTING, ALL_TIME, |_, cursor, row| {
        let mut next = |until_ms| {
            let read = |row: &mut Row| show(cursor.next(until_ms, row).unwrap());
            releasing(row, read).0
        };
        assert_eq!([next(5000), next(5000)], ["1=1.5", "4=4"]);
        // The gap is at the end of the step.
        assert_eq!([next(5000), next(5500)], ["5=stale", "later"]);
        assert_eq!([next(9000), next(9000)], ["6=6", "end"]);
    });
}

/// The storage gives up some samples while it returns them, and the cursor gives up each gap that it passes. The row
/// says how far that went.
#[test]
fn a_row_knows_what_its_cursor_released() {
    let sparse = [
        (1, Some(1.0)),
        (3, None),
        (5, Some(5.0)),
        (6, Some(6.0)),
        (8, None),
        (9, Some(9.0)),
    ];
    // Only here, on a page without holes, the storage gives up a sample by itself.
    let dense = [
        (1, None),
        (2, Some(2.0)),
        (3, Some(3.0)),
        (4, None),
        (5, Some(5.0)),
        (6, Some(6.0)),
    ];
    // The seconds that are returned, with the last gap before each.
    let sparse = (sparse, [(1, 0), (5, 3), (6, 3), (9, 8)]);
    let dense = (dense, [(2, 1), (3, 1), (5, 4), (6, 4)]);
    for (samples, returned) in [sparse, dense] {
        for (reads, (second, gap)) in returned.into_iter().enumerate() {
            let fake = agent(&samples);
            read(&fake, COUNTING, ALL_TIME, |_, cursor, row| {
                let mut through = 0;
                for _ in 0..=reads {
                    let released =
                        releasing(row, |row| cursor.next(9000, row).map(|_| ()).unwrap());
                    through = released.1.unwrap_or(through);
                }
                assert!(
                    (gap * 1000..=second * 1000).contains(&through),
                    "{second}: {through}"
                );
                assert!(
                    cursor.window(through + 1, row).is_ok(),
                    "{second}: {through}"
                );
                if through > 0 {
                    assert!(cursor.window(through, row).is_err(), "{second}: {through}");
                }
            });
        }
    }
}

#[test]
fn a_window_reads_again_what_was_not_released() {
    let fake = agent(&GAPS);
    read(&fake, COUNTING, ALL_TIME, |_, cursor, row| {
        let failure = |text: &str| Err::<(), _>(StorageError::Provider(text.into()));
        let error = cursor.window_next(9000, row).map(|_| ());
        assert_eq!(error, failure("window replay was not started"));
        while matches!(cursor.next(5000, row).unwrap(), CursorNext::Point(_)) {}
        cursor.release(3000, row).unwrap();
        assert_eq!(
            cursor.window(2000, row),
            failure("window outside retained input")
        );
        for first in [3000, 4000] {
            cursor.window(first, row).unwrap();
            let mut next = || show(cursor.window_next(5000, row).unwrap());
            if first == 3000 {
                assert_eq!(next(), "3=stale");
            }
            assert_eq!([next(), next(), next()], ["4=4", "5=stale", "end"]);
        }
        // The way forward goes on where it was.
        assert_eq!(show(cursor.next(9000, row).unwrap()), "6=6");
    });
}

#[test]
fn a_failed_read_ends_each_way_to_read() {
    let error = ReadError {
        cause: ReadCause::Checksum,
        system_errno: 5,
        file: 1,
        block: 2,
        slot: 3,
    };
    let text = "dbengine checksum error (file 1, block 2, slot 3, errno 5)";
    let failed = || Err::<(), _>(StorageError::Provider(text.into()));
    type Call = fn(&mut dyn VectorCursor, &mut Row) -> Result<(), StorageError>;
    let calls: [Call; 5] = [
        |cursor, row| cursor.next(9000, row).map(|_| ()),
        |cursor, row| releasing(row, |row| cursor.next(9000, row).map(|_| ())).0,
        |cursor, row| cursor.release(3000, row),
        |cursor, row| cursor.window(3000, row),
        |cursor, row| cursor.window_next(9000, row).map(|_| ()),
    ];
    for (at, call) in calls.into_iter().enumerate() {
        let fake = agent(&GAPS);
        fake.fail_read(Some(error));
        read(&fake, COUNTING, ALL_TIME, |_, cursor, row| {
            // The first read is one that needs the storage.
            if at > 1 {
                assert_eq!(cursor.next(9000, row).map(|_| ()), failed());
            }
            assert_eq!(call(cursor, row), failed(), "{at}");
        });
        fake.fail_read(None);
    }
}

#[test]
fn a_read_that_was_stopped_is_an_interruption() {
    let error = ReadError {
        cause: ReadCause::Cancelled,
        system_errno: 0,
        file: 0,
        block: 0,
        slot: 0,
    };
    let fake = agent(&GAPS);
    fake.fail_read(Some(error));
    read(&fake, COUNTING, ALL_TIME, |(query, stop), cursor, row| {
        // The storage gives up by itself, nobody stopped the query.
        let text = "dbengine cancelled error (file 0, block 0, slot 0, errno 0)";
        let failed = Err(StorageError::Provider(text.into()));
        assert_eq!(cursor.next(9000, row).map(|_| ()), failed);

        stop.store(true, Ordering::Relaxed);
        assert!(query.stop.check().is_err());
        let stopped = Err(StorageError::Interrupted(Interrupted::Cancelled));
        assert_eq!(cursor.next(9000, row).map(|_| ()), stopped);
    });
    fake.fail_read(None);
}

#[test]
fn the_store_has_the_work_of_a_cursor_after_the_cursor_is_closed() {
    let fake = agent(&GAPS);
    for reading in [COUNTING, Reading::default()] {
        let usage = request(&fake, "", |request| {
            request.query(reading, ALL_TIME, |query| {
                let control = request.control();
                let selector = selector("m");
                let select = selector.request(ALL_TIME);
                let mut selection = query.select(select, &control).unwrap();
                let series = selection.next(&control).unwrap().unwrap();
                let account = QueryAccounting::default();
                let mut row = row(&control, &account);
                for _ in 0..2 {
                    let mut cursor = series.vector_cursor(ALL_TIME, &control).unwrap();
                    while matches!(cursor.next(9000, &mut row).unwrap(), CursorNext::Point(_)) {}
                    assert_eq!(request.store.usage().points[1..], [0; 4]);
                }
            });
            request.store.usage()
        });
        let selection = usage.selection;
        let expected = if reading.count_selection {
            (12, 2, 2)
        } else {
            (0, 0, 0)
        };
        let actual = (
            usage.points[0],
            selection.cursors_opened,
            selection.readers_opened,
        );
        assert_eq!(actual, expected);
    }
}
