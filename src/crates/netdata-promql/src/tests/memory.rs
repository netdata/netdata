// SPDX-License-Identifier: GPL-3.0-or-later
//! Series in memory, for the tests of the HTTP API that need no Agent.
use netdata_promql_engine::{
    histogram::FloatHistogram,
    storage::{
        self, Control, CursorNext, LabelRef, Matcher, QueryProvider, Row, SampleRef,
        SampleValueRef, SelectionRequest, SeriesSelection, StorageError, TimeBounds, VectorCursor,
    },
};
use std::{cell::Cell, rc::Rc};

pub(crate) enum Value {
    Float(f64),
    Histogram(FloatHistogram),
}

pub(crate) struct Sample {
    pub(crate) time_ms: i64,
    pub(crate) value: Value,
}

/// The values from 1 at the seconds of the same number.
pub(crate) fn counter(index: usize) -> Sample {
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        value: Value::Float(index as f64 + 1.0),
    }
}

pub(crate) struct Series {
    pub(crate) labels: Vec<(Vec<u8>, Vec<u8>)>,
    pub(crate) count: usize,
    pub(crate) sample: fn(usize) -> Sample,
    /// Each read fails.
    pub(crate) fails: bool,
}

pub(crate) struct Memory {
    pub(crate) series: Vec<Series>,
    /// Whether a selection has only the series that match. The engine compares them in any case.
    pub(crate) filters: bool,
    pub(crate) series_opened: Cell<usize>,
    pub(crate) cursors_opened: Cell<usize>,
    /// What a query holds: itself, its selections, its series and its cursors.
    open: Rc<()>,
}

impl Memory {
    /// `counter_total` with the instances from 0.
    pub(crate) fn new(samples: usize, count: usize) -> Self {
        let series = |index: usize| Series {
            labels: vec![
                (b"__name__".to_vec(), b"counter_total".to_vec()),
                (b"instance".to_vec(), index.to_string().into_bytes()),
                (b"job".to_vec(), b"worker".to_vec()),
            ],
            count: samples,
            sample: counter,
            fails: false,
        };
        Self {
            series: (0..count).map(series).collect(),
            filters: true,
            series_opened: Cell::new(0),
            cursors_opened: Cell::new(0),
            open: Rc::default(),
        }
    }

    pub(crate) fn assert_closed(&self) {
        assert_eq!(Rc::strong_count(&self.open), 1);
    }
}

pub(crate) struct Query<'a> {
    memory: &'a Memory,
    _open: Rc<()>,
}

pub(crate) struct Selection<'a> {
    memory: &'a Memory,
    next: usize,
    matchers: Vec<Matcher>,
    _open: Rc<()>,
}

pub(crate) struct Handle<'a> {
    memory: &'a Memory,
    series: &'a Series,
    _open: Rc<()>,
}

pub(crate) struct Cursor<'a> {
    series: &'a Series,
    bounds: TimeBounds,
    next: usize,
    replay: usize,
    current: Sample,
    _open: Rc<()>,
}

impl storage::Provider for Memory {
    type Query<'a> = Query<'a>;

    fn open<'a>(&'a self, _: TimeBounds, control: &'a Control) -> Result<Query<'a>, StorageError> {
        control.check()?;
        Ok(Query {
            memory: self,
            _open: self.open.clone(),
        })
    }
}

impl QueryProvider for Query<'_> {
    type Selection<'a>
        = Selection<'a>
    where
        Self: 'a;

    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Selection<'_>, StorageError> {
        control.check()?;
        let matchers = if self.memory.filters {
            request.matchers().cloned().collect()
        } else {
            Vec::new()
        };
        Ok(Selection {
            memory: self.memory,
            next: 0,
            matchers,
            _open: self.memory.open.clone(),
        })
    }
}

impl<'a> SeriesSelection for Selection<'a> {
    type Series = Handle<'a>;

    fn next(&mut self, control: &Control) -> Result<Option<Handle<'a>>, StorageError> {
        let memory = self.memory;
        while let Some(series) = memory.series.get(self.next) {
            control.check()?;
            self.next += 1;
            let value = |name: &[u8]| {
                let label = series.labels.iter().find(|label| label.0 == name);
                label.map_or(&b""[..], |label| &label.1)
            };
            let matches = |matcher: &Matcher| matcher.matches(value(matcher.name()));
            if self.matchers.iter().all(matches) {
                memory.series_opened.update(|count| count + 1);
                return Ok(Some(Handle {
                    memory,
                    series,
                    _open: memory.open.clone(),
                }));
            }
        }
        Ok(None)
    }
}

impl storage::Series for Handle<'_> {
    type Vector<'a>
        = Cursor<'a>
    where
        Self: 'a;

    fn label_count(&self) -> usize {
        self.series.labels.len()
    }

    fn label(&self, index: usize) -> LabelRef<'_> {
        let (name, value) = &self.series.labels[index];
        LabelRef { name, value }
    }

    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Cursor<'_>, StorageError> {
        control.check()?;
        self.memory.cursors_opened.update(|count| count + 1);
        Ok(Cursor {
            series: self.series,
            bounds,
            next: 0,
            replay: 0,
            current: counter(0),
            _open: self.memory.open.clone(),
        })
    }
}

impl Cursor<'_> {
    /// The index of the first sample at or after `time_ms`.
    fn first(&self, time_ms: i64) -> usize {
        (0..self.series.count)
            .find(|&index| (self.series.sample)(index).time_ms >= time_ms)
            .unwrap_or(self.series.count)
    }

    /// The sample with this index, unless it is later than `until_ms`.
    fn point(&mut self, index: usize, until_ms: i64) -> Result<CursorNext<'_>, StorageError> {
        if self.series.fails {
            return Err(StorageError::Provider(b"a failed read".into()));
        }
        if index >= self.series.count {
            return Ok(CursorNext::End);
        }
        self.current = (self.series.sample)(index);
        let time_ms = self.current.time_ms;
        if time_ms > self.bounds.end_ms {
            return Ok(CursorNext::End);
        }
        if time_ms > until_ms {
            return Ok(CursorNext::BeforeNext);
        }
        let value = match &self.current.value {
            Value::Float(value) => SampleValueRef::Float(*value),
            Value::Histogram(value) => SampleValueRef::FloatHistogram(value.as_ref()),
        };
        Ok(CursorNext::Point(SampleRef {
            time_ms,
            start_time_ms: 0,
            value,
        }))
    }
}

impl VectorCursor for Cursor<'_> {
    fn next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        let index = self.next.max(self.first(self.bounds.start_ms));
        self.next = index;
        if index < self.series.count
            && (self.series.sample)(index).time_ms <= until_ms.min(self.bounds.end_ms)
        {
            self.next += 1;
        }
        self.point(index, until_ms)
    }

    fn release(&mut self, _: i64, _: &mut Row) -> Result<(), StorageError> {
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        self.replay = self.first(first_ms);
        Ok(())
    }

    fn window_next(&mut self, until_ms: i64, _: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        let index = self.replay;
        self.replay += 1;
        self.point(index, until_ms)
    }
}
