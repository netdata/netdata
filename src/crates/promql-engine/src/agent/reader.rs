// SPDX-License-Identifier: GPL-3.0-or-later
//! The Agent's reader as the engine's storage. Every handle that C opens has one owner here, which closes it.
use super::{interface as c, microseconds};
use crate::{
    base::accounting::QueryAccounting,
    frontend::ast::MatchType,
    http::{self, Description, Reading},
    model::point::{Point, Row},
    model::value::{SampleRef, SampleValueRef},
    storage::{self, Control, CursorNext, Interrupted, LabelRef, StorageError, TimeBounds},
};
use std::{
    ffi::c_void,
    panic::{AssertUnwindSafe, catch_unwind, resume_unwind},
};

impl c::Bytes {
    pub(super) fn of(value: &[u8]) -> Self {
        Self {
            data: value.as_ptr(),
            len: value.len(),
        }
    }

    /// # Safety
    /// The bytes must stay valid and unchanged for `'a`.
    pub(super) unsafe fn get<'a>(self) -> &'a [u8] {
        unsafe { slice(self.data, self.len) }
    }
}

/// C may give a null pointer for an empty array.
unsafe fn slice<'a, T>(data: *const T, len: usize) -> &'a [T] {
    if len == 0 {
        &[]
    } else {
        unsafe { std::slice::from_raw_parts(data, len) }
    }
}

fn bounds(value: TimeBounds) -> c::Bounds {
    c::Bounds {
        start_ms: value.start_ms,
        end_ms: value.end_ms,
    }
}

/// The reader of one request.
pub(super) struct Reader<'a>(pub(super) &'a c::Reader);

impl Reader<'_> {
    fn check(&self, status: c::Status) -> Result<(), StorageError> {
        match status {
            c::Status::Ok => Ok(()),
            c::Status::Cancelled => Err(Interrupted::Cancelled.into()),
            c::Status::Deadline => Err(Interrupted::Deadline.into()),
            c::Status::Failed => Err(StorageError::Provider(
                unsafe { (self.0.failure)(self.0.context).get() }.to_vec(),
            )),
            c::Status::End | c::Status::BeforeNext => {
                Err(StorageError::Invalid("invalid provider callback status"))
            }
        }
    }

    fn open(
        &self,
        time: TimeBounds,
        reading: Reading,
        control: &Control,
    ) -> Result<Opened<'_>, StorageError> {
        let (state, remaining) = control.check_remaining();
        state?;
        let read = c::Read {
            bounds: bounds(time),
            timeout_us: microseconds(remaining),
            tier: reading.tier.map_or(-1, |tier| tier as i32),
            absolute: reading.absolute,
            names_only: reading.names_only,
            count_selection: reading.count_selection,
        };
        self.check(unsafe { (self.0.open)(self.0.context, &read) })?;
        Ok(Opened(self))
    }
}

/// Closes the reader.
struct Opened<'a>(&'a Reader<'a>);

impl Drop for Opened<'_> {
    fn drop(&mut self) {
        unsafe { (self.0.0.close)(self.0.0.context) };
    }
}

impl http::Store for Reader<'_> {
    type Provider<'a>
        = Provider<'a>
    where
        Self: 'a;

    fn provider<'a>(&'a self, reading: Reading, account: &'a QueryAccounting) -> Provider<'a> {
        Provider {
            reader: self,
            reading,
            account,
        }
    }

    fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError> {
        struct Visit<'a> {
            visit: &'a mut dyn FnMut(Description<'_>),
            panic: Option<Box<dyn std::any::Any + Send>>,
        }

        // A panic must not unwind through the C frames between this function and `describe`.
        unsafe extern "C" fn take(data: *mut c_void, description: *const c::Description) -> bool {
            let (state, value) = unsafe { (&mut *data.cast::<Visit<'_>>(), &*description) };
            let result = catch_unwind(AssertUnwindSafe(|| unsafe {
                (state.visit)(Description {
                    name: value.name.get(),
                    kind: value.kind.get(),
                    help: value.help.get(),
                    unit: value.unit.get(),
                })
            }));
            state.panic = result.err();
            state.panic.is_none()
        }

        let whole_time = TimeBounds {
            start_ms: i64::MIN,
            end_ms: i64::MAX,
        };
        let _opened = self.open(whole_time, Reading::default(), control)?;
        let mut state = Visit { visit, panic: None };
        let status = unsafe {
            (self.0.describe)(
                self.0.context,
                c::Bytes::of(metric),
                take,
                (&raw mut state).cast(),
            )
        };
        if let Some(panic) = state.panic {
            resume_unwind(panic);
        }
        self.check(status)
    }

    fn usage(&self) -> c::Usage {
        unsafe { *(self.0.usage)(self.0.context) }
    }
}

pub(super) struct Provider<'a> {
    reader: &'a Reader<'a>,
    reading: Reading,
    account: &'a QueryAccounting,
}

/// A C handle and the function that closes it.
struct Owner<'a> {
    provider: &'a Provider<'a>,
    handle: *mut c_void,
    close: unsafe extern "C" fn(*mut c_void),
}

impl Drop for Owner<'_> {
    fn drop(&mut self) {
        self.provider.account.work(1);
        unsafe { (self.close)(self.handle) };
    }
}

pub(super) struct Query<'a> {
    provider: &'a Provider<'a>,
    _opened: Opened<'a>,
}

pub(super) struct Selection<'a> {
    owner: Owner<'a>,
}

pub(super) struct Series<'a> {
    owner: Owner<'a>,
    labels: Vec<LabelRef<'a>>,
}

pub(crate) struct Cursor<'a> {
    owner: Owner<'a>,
}

impl storage::Provider for Provider<'_> {
    type Query<'a>
        = Query<'a>
    where
        Self: 'a;

    fn open(&self, time: TimeBounds, control: &Control) -> Result<Query<'_>, StorageError> {
        Ok(Query {
            provider: self,
            _opened: self.reader.open(time, self.reading, control)?,
        })
    }
}

impl storage::QueryProvider for Query<'_> {
    fn requests_tier_plan(&self) -> bool {
        self.provider.reading.plans_tiers
    }

    fn set_tier_plan(&self, plan: storage::TierPlan) {
        let reader = self.provider.reader.0;
        let plan = c::TierPlan {
            coarsest_ms: plan.coarsest_ms,
            last_evaluation_ms: plan.last_evaluation_ms,
            counter: plan.counter,
            average: plan.average,
        };
        unsafe { (reader.tier_plan)(reader.context, &plan) };
    }

    type Selection<'a>
        = Selection<'a>
    where
        Self: 'a;

    fn select(
        &self,
        request: storage::SelectionRequest<'_>,
        _: &Control,
    ) -> Result<Selection<'_>, StorageError> {
        let provider = self.provider;
        let reader = provider.reader.0;
        let mut matchers = Vec::new();
        for matcher in request.matchers.iter().flatten() {
            provider.account.work(1);
            matchers.push(c::Matcher {
                kind: match matcher.kind {
                    MatchType::Equal => c::MatchKind::Equal,
                    MatchType::NotEqual => c::MatchKind::NotEqual,
                    MatchType::Regex => c::MatchKind::Regex,
                    MatchType::NotRegex => c::MatchKind::NotRegex,
                },
                name: c::Bytes::of(&matcher.name),
                value: c::Bytes::of(&matcher.value),
            });
        }
        let mut handle = std::ptr::null_mut();
        provider.reader.check(unsafe {
            (reader.selection_open)(
                reader.context,
                matchers.as_ptr(),
                matchers.len(),
                &mut handle,
            )
        })?;
        Ok(Selection {
            owner: Owner {
                provider,
                handle,
                close: reader.selection_close,
            },
        })
    }
}

impl<'a> storage::SeriesSelection for Selection<'a> {
    type Series = Series<'a>;

    fn next(&mut self, _: &Control) -> Result<Option<Series<'a>>, StorageError> {
        let provider = self.owner.provider;
        let reader = provider.reader.0;
        let mut series = c::Series {
            handle: std::ptr::null_mut(),
            labels: std::ptr::null(),
            label_count: 0,
        };
        let status = unsafe { (reader.selection_next)(self.owner.handle, &mut series) };
        if status == c::Status::End {
            return Ok(None);
        }
        provider.reader.check(status)?;
        let owner = Owner {
            provider,
            handle: series.handle,
            close: reader.series_close,
        };
        let labels = unsafe { slice(series.labels, series.label_count) }
            .iter()
            .map(|label| {
                provider.account.work(1);
                unsafe {
                    LabelRef {
                        name: label.name.get(),
                        value: label.value.get(),
                    }
                }
            })
            .collect();
        Ok(Some(Series { owner, labels }))
    }
}

impl storage::Series for Series<'_> {
    type Vector<'a>
        = Cursor<'a>
    where
        Self: 'a;

    fn label_count(&self) -> usize {
        self.labels.len()
    }

    fn label(&self, index: usize) -> LabelRef<'_> {
        self.labels[index]
    }

    fn borrowed_labels(&self) -> Option<storage::LabelsRef<'_>> {
        Some(&self.labels)
    }

    fn vector_cursor(&self, time: TimeBounds, _: &Control) -> Result<Cursor<'_>, StorageError> {
        let provider = self.owner.provider;
        let reader = provider.reader.0;
        let mut handle = std::ptr::null_mut();
        provider
            .reader
            .check(unsafe { (reader.cursor_open)(self.owner.handle, bounds(time), &mut handle) })?;
        Ok(Cursor {
            owner: Owner {
                provider,
                handle,
                close: reader.cursor_close,
            },
        })
    }
}

impl Cursor<'_> {
    fn reader(&self) -> &c::Reader {
        self.owner.provider.reader.0
    }

    fn check(&self, status: c::Status) -> Result<(), StorageError> {
        self.owner.provider.reader.check(status)
    }

    // The forward scan needs a small stack frame, and a point is by far the most common result.
    #[inline(never)]
    fn no_point(&self, status: c::Status) -> Result<CursorNext<'static>, StorageError> {
        match status {
            c::Status::End => Ok(CursorNext::End),
            c::Status::BeforeNext => Ok(CursorNext::BeforeNext),
            _ => {
                self.check(status)?;
                Err(StorageError::Invalid("invalid provider point status"))
            }
        }
    }
}

fn point(sample: c::Sample) -> CursorNext<'static> {
    CursorNext::Point(Point {
        sample: SampleRef {
            time_ms: sample.time_ms,
            start_time_ms: 0,
            value: SampleValueRef::Float(f64::from_bits(sample.value_bits)),
        },
        rollup_interval_s: 0,
    })
}

impl storage::VectorCursor for Cursor<'_> {
    #[inline(never)]
    fn next(&mut self, until_ms: i64, row: &mut Row) -> Result<CursorNext<'_>, StorageError> {
        let mut sample = c::Sample::default();
        let status = unsafe {
            (self.reader().cursor_next)(
                self.owner.handle,
                until_ms,
                row.release_slot(),
                &mut sample,
            )
        };
        if status != c::Status::Ok {
            return self.no_point(status);
        }
        row.work(1);
        Ok(point(sample))
    }

    fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        self.check(unsafe { (self.reader().cursor_release)(self.owner.handle, from_ms) })
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), StorageError> {
        self.check(unsafe { (self.reader().cursor_window)(self.owner.handle, first_ms) })
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let mut sample = c::Sample::default();
        let status =
            unsafe { (self.reader().cursor_window_next)(self.owner.handle, until_ms, &mut sample) };
        if status != c::Status::Ok {
            return self.no_point(status);
        }
        row.work(1);
        Ok(point(sample))
    }
}
