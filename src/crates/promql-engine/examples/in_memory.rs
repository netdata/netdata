// SPDX-License-Identifier: GPL-3.0-or-later
//! The engine over series in memory: a data source, one expression at one time and over a range, a wrong expression, and
//! a stop from another thread. Run it with `cargo run -p netdata-promql-engine --example in_memory`.
use netdata_promql_engine::{
    Answer, CompiledQuery, EngineOptions, Error, ErrorKind, QueryTime, Timestamp, Value,
    storage::{
        self, Control, CursorNext, LabelRef, Provider, QueryProvider, Row, SampleRef,
        SelectionRequest, SeriesSelection, StorageError, TimeBounds, VectorCursor,
    },
};
use std::{thread, time::Duration};

/// A series: its labels in the order of their names, and its samples in the order of their times.
struct Series {
    labels: Vec<(&'static str, String)>,
    samples: Vec<(i64, f64)>,
}

struct Memory(Vec<Series>);

impl Provider for Memory {
    type Query<'a> = &'a Memory;

    fn open<'a>(&'a self, _: TimeBounds, _: &'a Control) -> Result<Self::Query<'a>, StorageError> {
        Ok(self)
    }
}

impl QueryProvider for &Memory {
    type Selection<'a>
        = Selection<'a>
    where
        Self: 'a;

    fn select(
        &self,
        request: SelectionRequest<'_>,
        _: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        let matches = |series: &&Series| {
            request.matchers().all(|matcher| {
                let mut labels = series.labels.iter();
                let label = labels.find(|label| label.0.as_bytes() == matcher.name());
                matcher.matches(label.map_or(b"", |label| label.1.as_bytes()))
            })
        };
        let found: Vec<_> = self.0.iter().filter(matches).collect();
        Ok(Selection(found.into_iter()))
    }
}

/// The series that match, not yet given to the engine.
struct Selection<'a>(std::vec::IntoIter<&'a Series>);

impl<'a> SeriesSelection for Selection<'a> {
    type Series = &'a Series;

    fn next(&mut self, control: &Control) -> Result<Option<&'a Series>, StorageError> {
        control.check()?;
        Ok(self.0.next())
    }
}

impl storage::Series for &Series {
    type Vector<'a>
        = Cursor<'a>
    where
        Self: 'a;

    fn label_count(&self) -> usize {
        self.labels.len()
    }

    fn label(&self, index: usize) -> LabelRef<'_> {
        let (name, value) = &self.labels[index];
        LabelRef {
            name: name.as_bytes(),
            value: value.as_bytes(),
        }
    }

    fn vector_cursor(&self, bounds: TimeBounds, _: &Control) -> Result<Cursor<'_>, StorageError> {
        let first = self.samples.partition_point(|s| s.0 < bounds.start_ms);
        let end = self.samples.partition_point(|s| s.0 <= bounds.end_ms);
        Ok(Cursor {
            samples: &self.samples[first..end],
            next: 0,
            replay: 0,
        })
    }
}

/// Two positions in the samples. All of them stay in memory, so there is nothing to free.
struct Cursor<'a> {
    samples: &'a [(i64, f64)],
    next: usize,
    replay: usize,
}

impl Cursor<'_> {
    fn first(&self, time_ms: i64) -> usize {
        self.samples.partition_point(|sample| sample.0 < time_ms)
    }
}

impl VectorCursor for Cursor<'_> {
    fn next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        Ok(match self.samples.get(self.next) {
            None => CursorNext::End,
            Some(&(time_ms, _)) if time_ms > until_ms => CursorNext::BeforeNext,
            Some(&(time_ms, value)) => {
                self.next += 1;
                CursorNext::Point(SampleRef::float(time_ms, value))
            }
        })
    }

    fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        self.next = self.next.max(self.first(from_ms));
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        self.replay = self.first(first_ms);
        Ok(())
    }

    fn window_next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        Ok(match self.samples[..self.next].get(self.replay) {
            Some(&(time_ms, value)) if time_ms <= until_ms => {
                self.replay += 1;
                CursorNext::Point(SampleRef::float(time_ms, value))
            }
            _ => CursorNext::End,
        })
    }
}

fn print(answer: &Answer) {
    match &answer.value {
        Value::Scalar(point) => println!("  {}", point.value),
        Value::String(point) => println!("  {}", String::from_utf8_lossy(&point.value)),
        Value::Vector(all) | Value::Matrix(all) => {
            for series in all {
                print!("  {}", series.labels);
                for point in &series.floats {
                    print!(" {}@{}", point.value, point.time_ms / 1000);
                }
                println!();
            }
        }
    }
    for warning in answer.warnings.iter().chain(&answer.infos) {
        println!("  note: {}", String::from_utf8_lossy(warning));
    }
}

fn main() -> Result<(), Error> {
    // Two disks, one sample every 10 seconds for an hour.
    let disk = |name: &str, step: f64| Series {
        labels: vec![("__name__", "disk_reads".into()), ("disk", name.into())],
        samples: (0..=360).map(|n| (n * 10_000, n as f64 * step)).collect(),
    };
    let memory = Memory(vec![disk("sda", 20.0), disk("sdb", 5.0)]);

    // Compiled once.
    let source = "rate(disk_reads[1m]) > 0.1";
    let query = CompiledQuery::new(source, EngineOptions::default())?;
    let time = |seconds: i64| Timestamp::from_unix_milliseconds(seconds * 1000);

    println!("{source} at one time:");
    let instant = QueryTime::Instant(time(600));
    let answer = query.evaluate(&memory, instant, &Control::default())?;
    print(&answer);
    if let Value::Vector(busy) = &answer.value {
        for disk in busy.iter().filter_map(|series| series.labels.get("disk")) {
            println!("  busy: {}", String::from_utf8_lossy(disk));
        }
    }

    println!("{source} over a range:");
    let range = QueryTime::Range {
        start: time(600),
        end: time(720),
        step: Duration::from_secs(60),
    };
    print(&query.evaluate(&memory, range, &Control::default())?);

    let wrong = CompiledQuery::new("sum(disk_reads)\n  by disk", EngineOptions::default());
    let error = wrong.expect_err("`by` needs parentheses");
    let place = error.position().expect("an error of the expression");
    println!("line {}, column {}: {error}", place.line, place.column);

    // A query that would take long ends soon after another thread stops it.
    let long = CompiledQuery::new(
        "max_over_time(disk_reads[1h:1ms])",
        EngineOptions::default(),
    )?;
    let forever = QueryTime::Range {
        start: time(0),
        end: time(1_000_000),
        step: Duration::from_millis(1),
    };
    let control = Control::default();
    let stopped = thread::scope(|scope| {
        let query = scope.spawn(|| long.evaluate(&memory, forever, &control));
        thread::sleep(Duration::from_millis(50));
        control.cancellation.cancel();
        query.join().expect("an evaluation does not panic")
    });
    let error = stopped.expect_err("the query was stopped");
    assert_eq!(error.kind(), ErrorKind::Cancelled);
    println!("stopped: {error}");
    Ok(())
}
