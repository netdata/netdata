// SPDX-License-Identifier: GPL-3.0-or-later
//! Foreign owners retain one bounded borrowed page and close successful opens exactly once.
use super::{
    checked::{self, Footprint, Invalid},
    types,
};
use crate::{
    accounting::{AccountedVec, MemoryKind, MemoryLease, QueryAccounting},
    histogram::{FloatHistogramRef, IntegerHistogramRef},
    storage::{
        self, AdaptedPage, Control, Interrupted, LabelRef, PageSamples, ProviderDiagnosticRef,
        ProviderResources, SampleAccess, SamplePage, StorageError, TimeBounds,
    },
    value::{SampleRef, SampleValueRef},
};
use std::ffi::c_void;

// Private opt-in for Netdata's allocation handles. A zero value returned by
// an arbitrary callback says nothing about its next snapshot.
#[cfg(any(test, feature = "netdata-provider"))]
// Tests also need one address across independently optimized codegen units.
#[unsafe(no_mangle)]
pub(super) extern "C" fn netdata_promql_accounted_resources(
    _: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) -> types::Resources {
    types::Resources::default()
}

impl From<Invalid> for StorageError {
    fn from(error: Invalid) -> Self {
        Self::Invalid(error.0)
    }
}
fn resources(value: types::Resources) -> ProviderResources {
    ProviderResources {
        held_bytes: value.held_bytes,
        shared_cache_bytes: value.shared_cache_bytes,
    }
}
fn bounds(value: TimeBounds) -> types::Bounds {
    types::Bounds {
        start_ms: value.start_ms,
        end_ms: value.end_ms,
    }
}

// Internal HTTP binding in provider.h. ABI5 providers always use the full typed point.
#[repr(C)]
#[derive(Default)]
pub struct Scalar {
    time_ms: i64,
    bits: u64,
}

pub(super) type NextScalar = unsafe extern "C" fn(
    *mut c_void,
    i64,
    *const types::CallbackControl,
    *mut i64,
    *mut Scalar,
    *mut types::Bytes,
) -> u32;

pub(crate) struct Provider<'a> {
    table: types::Provider,
    account: &'a QueryAccounting,
    next: types::NextCallback,
    replay_next: types::NextCallback,
    #[cfg(feature = "netdata-provider")]
    pub(super) next_scalar: Option<NextScalar>,
}
impl<'a> Provider<'a> {
    pub(crate) unsafe fn new(
        table: *const types::Provider,
        account: &'a QueryAccounting,
    ) -> Result<Self, Invalid> {
        let table = unsafe { checked::versioned(table) }?;
        let (Some(next), Some(replay_next)) = (table.cursor_next, table.cursor_window_next) else {
            return Err(Invalid("missing provider callback"));
        };
        if table.query_open.is_none()
            || table.query_close.is_none()
            || table.query_resources.is_none()
            || table.selection_open.is_none()
            || table.selection_close.is_none()
            || table.selection_resources.is_none()
            || table.selection_next.is_none()
            || table.series_close.is_none()
            || table.series_resources.is_none()
            || table.cursor_open.is_none()
            || table.cursor_close.is_none()
            || table.cursor_resources.is_none()
            || table.cursor_release.is_none()
            || table.cursor_window.is_none()
        {
            return Err(Invalid("missing provider callback"));
        }
        let temporary = [
            table.temporary_create.is_some(),
            table.temporary_read.is_some(),
            table.temporary_write.is_some(),
            table.temporary_resources.is_some(),
            table.temporary_close.is_some(),
        ]
        .into_iter()
        .filter(|present| *present)
        .count();
        if temporary != 0 && temporary != 5 {
            return Err(Invalid("incomplete temporary storage callbacks"));
        }
        Ok(Self {
            table,
            account,
            next,
            replay_next,
            #[cfg(feature = "netdata-provider")]
            next_scalar: None,
        })
    }
    unsafe fn status(&self, status: u32, error: types::Bytes) -> Result<(), StorageError> {
        match status {
            types::OK => Ok(()),
            types::PROVIDER_ERROR => Err(StorageError::Provider(unsafe {
                checked::returned_error(error, self.account)
            }?)),
            types::CANCELLED => Err(Interrupted::Cancelled.into()),
            types::DEADLINE => Err(Interrupted::Deadline.into()),
            _ => Err(StorageError::Invalid("invalid provider callback status")),
        }
    }
}
struct Owner<'a> {
    provider: &'a Provider<'a>,
    handle: *mut c_void,
    close: types::Close,
    resource: types::ResourceCallback,
}
impl Owner<'_> {
    fn resources(&self) -> ProviderResources {
        self.provider.account.work(1);
        resources(unsafe {
            (self.resource)(
                self.provider.table.context,
                self.handle,
                checked::accounting_context(self.provider.account),
            )
        })
    }
}
impl Drop for Owner<'_> {
    fn drop(&mut self) {
        self.provider.account.work(1);
        // Status, rather than the token's value, transferred ownership.
        unsafe {
            (self.close)(
                self.provider.table.context,
                self.handle,
                checked::accounting_context(self.provider.account),
            )
        };
    }
}
pub(crate) struct Query<'a> {
    owner: Owner<'a>,
}
pub(crate) struct Selection<'a> {
    owner: Owner<'a>,
    diagnostics: AccountedVec<ProviderDiagnosticRef<'a>>,
}
pub(crate) struct Series<'a> {
    owner: Owner<'a>,
    labels: AccountedVec<LabelRef<'a>>,
}
pub(crate) struct Cursor<'a> {
    owner: Owner<'a>,
    point: ValidatedPoint,
    borrowed: MemoryLease,
    // Frozen comparison adapter state; streaming does not use these fields.
    bounds: TimeBounds,
    to: Option<i64>,
    replay: bool,
    replay_done: bool,
}

#[derive(Default)]
struct ValidatedPoint {
    point: types::Point,
    valid: bool,
}

// The ABI keeps this point and its nested arrays immutable until cursor mutation.
unsafe impl Send for ValidatedPoint {}
unsafe impl Sync for ValidatedPoint {}

impl SampleAccess for ValidatedPoint {
    fn len(&self) -> usize {
        usize::from(self.valid)
    }
    fn sample(&self, index: usize) -> SampleRef<'_> {
        assert_eq!(index, 0);
        assert!(self.valid);
        let sample = self.point.sample;
        let value = if sample.value.kind == types::VALUE_FLOAT {
            SampleValueRef::Float(f64::from_bits(unsafe { sample.value.payload.float_bits }))
        } else {
            unsafe { histogram_value(sample.value, None) }
                .expect("validated immutable foreign histogram")
        };
        SampleRef {
            time_ms: sample.time_ms,
            start_time_ms: sample.start_time_ms,
            value,
        }
    }
}
impl std::fmt::Debug for ValidatedPoint {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter
            .debug_list()
            .entries((0..self.len()).map(|index| self.sample(index)))
            .finish()
    }
}
struct Temporary<'a> {
    owner: Owner<'a>,
    count: u64,
}
impl Query<'_> {
    fn temporary(
        &self,
        request: storage::TemporaryFloatBitsRequest<'_>,
        control: &Control,
    ) -> Result<Option<Temporary<'_>>, StorageError> {
        request.extent_bytes()?;
        let provider = self.owner.provider;
        let table = &provider.table;
        let Some(create) = table.temporary_create else {
            return Ok(None);
        };
        control.check()?;
        let mut handle = std::ptr::null_mut();
        let mut error = types::Bytes::default();
        let status = unsafe {
            create(
                table.context,
                self.owner.handle,
                request.value_count,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut handle,
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }?;
        Ok(Some(Temporary {
            owner: Owner {
                provider,
                handle,
                close: table.temporary_close.expect("validated temporary close"),
                resource: table
                    .temporary_resources
                    .expect("validated temporary resources"),
            },
            count: request.value_count,
        }))
    }
}
impl Temporary<'_> {
    fn range(&self, offset: u64, len: usize) -> Result<u64, StorageError> {
        let len =
            u64::try_from(len).map_err(|_| StorageError::Invalid("temporary transfer overflow"))?;
        if offset.checked_add(len).is_none_or(|end| end > self.count) {
            return Err(StorageError::Invalid("temporary transfer out of bounds"));
        }
        Ok(len)
    }
}
impl storage::TemporaryFloatBits for Temporary<'_> {
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn read_into(
        &mut self,
        offset: u64,
        values: &mut [u64],
        control: &Control,
    ) -> Result<(), StorageError> {
        let len = self.range(offset, values.len())?;
        control.check()?;
        let provider = self.owner.provider;
        let mut transferred = 0;
        let mut error = types::Bytes::default();
        let status = unsafe {
            provider
                .table
                .temporary_read
                .expect("validated temporary read")(
                provider.table.context,
                self.owner.handle,
                offset,
                values.as_mut_ptr(),
                len,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut transferred,
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }?;
        if transferred != len {
            return Err(StorageError::Invalid(
                "temporary read returned incorrect length",
            ));
        }
        Ok(())
    }
    fn write_at(
        &mut self,
        offset: u64,
        values: &[u64],
        control: &Control,
    ) -> Result<(), StorageError> {
        let len = self.range(offset, values.len())?;
        control.check()?;
        let provider = self.owner.provider;
        let mut transferred = 0;
        let mut error = types::Bytes::default();
        let status = unsafe {
            provider
                .table
                .temporary_write
                .expect("validated temporary write")(
                provider.table.context,
                self.owner.handle,
                offset,
                values.as_ptr(),
                len,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut transferred,
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }?;
        if transferred != len {
            return Err(StorageError::Invalid(
                "temporary write returned incorrect length",
            ));
        }
        Ok(())
    }
}

impl storage::Provider for Provider<'_> {
    type Query<'a>
        = Query<'a>
    where
        Self: 'a;
    fn open(&self, time: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError> {
        let table = &self.table;
        let close = table.query_close.expect("validated query close");
        let resource = table.query_resources.expect("validated query resources");
        let mut handle = std::ptr::null_mut();
        let mut error = types::Bytes::default();
        let status = unsafe {
            table.query_open.expect("validated query open")(
                table.context,
                bounds(time),
                checked::Callback::new(control, self.account).as_ptr(),
                &mut handle,
                &mut error,
            )
        };
        unsafe { self.status(status, error) }?;
        Ok(Query {
            owner: Owner {
                provider: self,
                handle,
                close,
                resource,
            },
        })
    }
}
impl storage::QueryProvider for Query<'_> {
    #[cfg(any(test, feature = "netdata-provider"))]
    fn needs_row_snapshots(&self) -> bool {
        let table = &self.owner.provider.table;
        let accounted: types::ResourceCallback = netdata_promql_accounted_resources;
        [
            table.query_resources,
            table.selection_resources,
            table.series_resources,
            table.cursor_resources,
        ]
        .into_iter()
        .any(|slot| !slot.is_some_and(|f| std::ptr::fn_addr_eq(f, accounted)))
    }

    fn requests_tier_plan(&self) -> bool {
        self.owner.provider.table.query_tier_plan.is_some()
    }
    fn can_use_tier_lookback(&self) -> bool {
        self.owner.provider.table.series_selector_span.is_some()
    }
    fn set_tier_plan_with_lookback(
        &self,
        ceiling_ms: i64,
        last_ms: i64,
        counter: bool,
        average: bool,
        implicit_first_ms: i64,
    ) {
        if let Some(set) = self.owner.provider.table.query_tier_plan {
            unsafe {
                set(
                    self.owner.handle,
                    ceiling_ms,
                    last_ms,
                    counter,
                    average,
                    implicit_first_ms,
                )
            };
        }
    }

    type Selection<'a>
        = Selection<'a>
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn open_temporary_float_bits(
        &self,
        request: storage::TemporaryFloatBitsRequest<'_>,
        control: &Control,
    ) -> Result<Option<storage::OwnedTemporary<'_>>, StorageError> {
        control.check()?;
        Ok(self
            .temporary(request, control)?
            .map(|store| storage::OwnedTemporary::new(store, self.owner.provider.account)))
    }
    fn with_temporary_float_bits<R>(
        &self,
        request: storage::TemporaryFloatBitsRequest<'_>,
        control: &Control,
        visit: impl for<'a> FnOnce(&'a mut dyn storage::TemporaryFloatBits) -> R,
    ) -> Result<R, StorageError> {
        let mut store = self.temporary(request, control)?.ok_or_else(|| {
            storage::temporary_storage_error(
                self.owner.provider.account,
                b"temporary float storage unavailable",
            )
        })?;
        Ok(visit(&mut store))
    }
    fn select(
        &self,
        request: storage::SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        let provider = self.owner.provider;
        let table = &provider.table;
        let close = table.selection_close.expect("validated selection close");
        let resource = table
            .selection_resources
            .expect("validated selection resources");
        let mut matchers = AccountedVec::new(provider.account, MemoryKind::Workspace);
        let mut grouping = AccountedVec::new(provider.account, MemoryKind::Workspace);
        for matcher in request.matchers.iter().flatten() {
            control.check()?;
            provider.account.work(1);
            matchers.push(types::Matcher {
                kind: matcher.kind as u32,
                reserved: 0,
                name: types::Bytes::of(&matcher.name),
                value: types::Bytes::of(&matcher.value),
            });
        }
        for name in request.hints.grouping.into_iter().flatten() {
            control.check()?;
            provider.account.work(1);
            grouping.push(types::Bytes::of(name));
        }
        let request = types::SelectionRequest {
            matchers: types::Matchers {
                data: matchers.as_ptr(),
                len: matchers.len() as u64,
            },
            bounds: bounds(request.bounds),
            step_ms: request.hints.step_ms,
            range_ms: request.hints.range_ms,
            function: types::Bytes::of(request.hints.function.as_bytes()),
            by: u32::from(request.hints.by),
            grouping_present: u32::from(request.hints.grouping.is_some()),
            grouping: types::ByteArray {
                data: grouping.as_ptr(),
                len: grouping.len() as u64,
            },
        };
        control.check()?;
        let mut handle = std::ptr::null_mut();
        let mut error = types::Bytes::default();
        let status = unsafe {
            table.selection_open.expect("validated selection open")(
                table.context,
                self.owner.handle,
                &request,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut handle,
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }?;
        Ok(Selection {
            owner: Owner {
                provider,
                handle,
                close,
                resource,
            },
            diagnostics: AccountedVec::new(provider.account, MemoryKind::Workspace),
        })
    }
}
impl<'a> storage::SeriesSelection for Selection<'a> {
    type Owner = storage::TrackResources;
    type Series = Series<'a>;
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        self.diagnostics.clear();
        let provider = self.owner.provider;
        let table = &provider.table;
        let close = table.series_close.expect("validated series close");
        let resource = table.series_resources.expect("validated series resources");
        let mut series = types::SeriesOpen::default();
        let mut diagnostics = types::ProviderDiagnostics::default();
        let mut error = types::Bytes::default();
        let status = unsafe {
            table.selection_next.expect("validated selection next")(
                table.context,
                self.owner.handle,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut series,
                &mut diagnostics,
                &mut error,
            )
        };
        if status == types::OK {
            let owner = Owner {
                provider,
                handle: series.handle,
                close,
                resource,
            };
            let mut result = Series {
                owner,
                labels: AccountedVec::new(provider.account, MemoryKind::Workspace),
            };
            let labels = unsafe { checked::slice(series.labels.data, series.labels.len) }?;
            for label in labels {
                control.check()?;
                provider.account.work(1);
                result.labels.push_with_capacity_hint(
                    LabelRef {
                        name: unsafe { checked::bytes(label.name) }?,
                        value: unsafe { checked::bytes(label.value) }?,
                    },
                    labels.len(),
                );
            }
            control.check()?;
            return Ok(Some(result));
        }
        // Retain returned error bytes before resource callbacks or terminal-diagnostic construction.
        let returned = if status == types::END {
            Ok(())
        } else {
            unsafe { provider.status(status, error) }
        };
        let diagnostic_control = returned.is_ok().then_some(control);
        if let Some(control) = diagnostic_control {
            control.check()?;
        }
        let notes = unsafe { checked::slice(diagnostics.data, diagnostics.len) }?;
        for note in notes {
            if let Some(control) = diagnostic_control {
                control.check()?;
            }
            provider.account.work(1);
            let severity = match note.severity {
                0 => crate::annotations::Severity::Info,
                1 => crate::annotations::Severity::Warning,
                _ => return Err(StorageError::Invalid("invalid diagnostic severity")),
            };
            let position = if checked::present(note.position_present)? {
                Some(crate::frontend::Span {
                    start: usize::try_from(note.position.start)
                        .map_err(|_| Invalid("diagnostic position overflow"))?,
                    end: usize::try_from(note.position.end)
                        .map_err(|_| Invalid("diagnostic position overflow"))?,
                })
            } else {
                None
            };
            self.diagnostics.push(ProviderDiagnosticRef {
                message: unsafe { checked::bytes(note.message) }?,
                severity,
                position,
            });
        }
        returned?;
        if let Some(control) = diagnostic_control {
            control.check()?;
        }
        Ok(None)
    }
    fn diagnostic_count(&self) -> usize {
        self.diagnostics.len()
    }
    fn diagnostic<R>(
        &self,
        index: usize,
        visit: impl for<'note> FnOnce(ProviderDiagnosticRef<'note>) -> R,
    ) -> R {
        visit(self.diagnostics[index])
    }
}
impl storage::Series for Series<'_> {
    type Owner = storage::TrackResources;
    fn native_selector_span(&self) -> storage::SelectorSpan {
        self.owner.provider.table.series_selector_span.map_or_else(
            storage::SelectorSpan::default,
            |span| unsafe {
                let span = span(self.owner.handle);
                storage::SelectorSpan {
                    first_ms: span.first_ms,
                    widest_ms: span.widest_ms,
                }
            },
        )
    }
    #[cfg(feature = "qualification")]
    fn qualification_handle(&self) -> *const std::ffi::c_void {
        self.owner.handle
    }
    type Cursor<'a>
        = Cursor<'a>
    where
        Self: 'a;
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
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn cursor(
        &self,
        time: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError> {
        let provider = self.owner.provider;
        let table = &provider.table;
        let close = table.cursor_close.expect("validated cursor close");
        let resource = table.cursor_resources.expect("validated cursor resources");
        let mut cursor = types::CursorOpen::default();
        let mut error = types::Bytes::default();
        let status = unsafe {
            table.cursor_open.expect("validated cursor open")(
                table.context,
                self.owner.handle,
                bounds(time),
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut cursor,
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }?;
        let owner = Owner {
            provider,
            handle: cursor.handle,
            close,
            resource,
        };
        Ok(Cursor {
            owner,
            point: ValidatedPoint::default(),
            borrowed: provider.account.hold(MemoryKind::BorrowedView, 0),
            bounds: time,
            to: None,
            replay: false,
            replay_done: false,
        })
    }

    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        self.cursor(bounds, control)
    }
}
impl Cursor<'_> {
    fn page_samples(&self) -> PageSamples<'_> {
        PageSamples::Adapted(AdaptedPage {
            samples: &self.point,
            observation: &self.borrowed,
            rollup_interval_s: self.point.point.rollup_interval_s,
        })
    }

    fn invalidate(&mut self) {
        self.point.valid = false;
        if self.borrowed.bytes() != 0 {
            self.borrowed.resize(0);
        }
    }

    #[inline(always)]
    fn credit_point(callback: &checked::Callback<'_>, row: Option<&crate::point::Row<'_>>) {
        if let Some(row) = row {
            row.work(1);
            row.sample_fetched();
        } else {
            callback.account.work(1);
            callback.account.samples_fetched(1);
        }
    }

    #[inline(always)]
    fn validated_point(
        &mut self,
        callback: &checked::Callback<'_>,
        row: Option<&crate::point::Row<'_>>,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        let point = &self.point.point;
        let sample = &point.sample;
        if point.reserved != 0 || point.sample.value.reserved != 0 {
            return Err(Invalid("nonzero reserved point field").into());
        }
        Self::credit_point(callback, row);
        if sample.value.kind == types::VALUE_FLOAT {
            let bits = unsafe { sample.value.payload.float_bits };
            return self.finish_point(callback, row, SampleValueRef::Float(f64::from_bits(bits)));
        }
        self.validated_histogram(callback, row)
    }

    // Keep the histogram view and footprint off the float cursor's stack.
    #[inline(never)]
    fn validated_histogram(
        &mut self,
        callback: &checked::Callback<'_>,
        row: Option<&crate::point::Row<'_>>,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        let mut footprint = Footprint::new(callback.account);
        let value =
            unsafe { histogram_value(self.point.point.sample.value, Some(&mut footprint)) }?;
        self.borrowed.resize(footprint.bytes()?);
        self.finish_point(callback, row, value)
    }

    #[inline(always)]
    fn finish_point<'a>(
        &'a mut self,
        callback: &checked::Callback<'_>,
        row: Option<&crate::point::Row<'_>>,
        value: SampleValueRef<'a>,
    ) -> Result<storage::CursorNext<'a>, StorageError> {
        if row.is_none() {
            callback.control.check()?;
        }
        self.point.valid = true;
        let point = &self.point.point;
        Ok(storage::CursorNext::Point(crate::point::Point {
            sample: SampleRef {
                time_ms: point.sample.time_ms,
                start_time_ms: point.sample.start_time_ms,
                value,
            },
            rollup_interval_s: point.rollup_interval_s,
        }))
    }

    // Keep typed point validation out of the HTTP scalar callback's frame.
    #[cfg_attr(feature = "netdata-provider", inline(never))]
    fn next_typed_with(
        &mut self,
        until_ms: i64,
        row: &crate::point::Row,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        self.next_impl::<false>(until_ms, &row.callback, Some(row))
    }

    #[inline(always)]
    fn next_impl<const REPLAY: bool>(
        &mut self,
        until_ms: i64,
        callback: &checked::Callback<'_>,
        row: Option<&crate::point::Row<'_>>,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        self.invalidate();
        let provider = self.owner.provider;
        let next = if REPLAY {
            provider.replay_next
        } else {
            provider.next
        };
        // An external provider can omit writes. Keep initialized ABI fields for each call.
        self.point.point = types::Point::default();
        let mut error = types::Bytes::default();
        let status = unsafe {
            next(
                provider.table.context,
                self.owner.handle,
                until_ms,
                callback.as_ptr(),
                &mut self.point.point,
                &mut error,
            )
        };
        if status == types::OK {
            return self.validated_point(callback, row);
        }
        self.point_status::<REPLAY>(status, error)
    }

    // Error translation needs more stack space than a successful scalar read.
    #[cfg_attr(feature = "netdata-provider", inline(never))]
    fn point_status<const REPLAY: bool>(
        &self,
        status: u32,
        error: types::Bytes,
    ) -> Result<storage::CursorNext<'static>, StorageError> {
        match status {
            types::END => Ok(storage::CursorNext::End),
            types::BEFORE_NEXT if !REPLAY => Ok(storage::CursorNext::BeforeNext),
            types::BEFORE_NEXT => Err(StorageError::Invalid("replay returned BEFORE_NEXT")),
            _ => {
                unsafe { self.owner.provider.status(status, error) }?;
                Err(StorageError::Invalid("invalid provider point status"))
            }
        }
    }

    #[inline]
    fn release_impl(
        &mut self,
        from_ms: i64,
        callback: &checked::Callback<'_>,
    ) -> Result<(), StorageError> {
        self.invalidate();
        let provider = self.owner.provider;
        let mut error = types::Bytes::default();
        let status = unsafe {
            provider
                .table
                .cursor_release
                .expect("validated cursor release")(
                provider.table.context,
                self.owner.handle,
                from_ms,
                callback.as_ptr(),
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }
    }

    fn window_impl(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.invalidate();
        let provider = self.owner.provider;
        let mut error = types::Bytes::default();
        let status = unsafe {
            provider
                .table
                .cursor_window
                .expect("validated cursor window")(
                provider.table.context,
                self.owner.handle,
                first_ms,
                checked::Callback::new(control, provider.account).as_ptr(),
                &mut error,
            )
        };
        unsafe { provider.status(status, error) }
    }

    fn frozen_next(
        &mut self,
        callback: &checked::Callback<'_>,
        snapshot: &mut ProviderResources,
        row: Option<&crate::point::Row<'_>>,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        let result = if self.replay && !self.replay_done {
            let until = self.to.unwrap_or(self.bounds.end_ms);
            match self.next_impl::<true>(until, callback, row) {
                Ok(storage::CursorNext::Point(_)) => Ok(Some(())),
                Ok(storage::CursorNext::End) => {
                    // A replay ending at `to` is not terminal: resume with the first unread point.
                    self.replay = false;
                    self.replay_done = false;
                    return self.frozen_next(callback, snapshot, row);
                }
                Ok(storage::CursorNext::BeforeNext) => {
                    Err(StorageError::Invalid("replay returned BEFORE_NEXT"))
                }
                Err(error) => Err(error),
            }
        } else {
            self.replay = false;
            self.replay_done = false;
            match self.next_impl::<false>(self.bounds.end_ms, callback, row) {
                Ok(storage::CursorNext::Point(point)) => {
                    self.to = Some(point.sample.time_ms);
                    Ok(Some(()))
                }
                Ok(storage::CursorNext::End) => {
                    self.to = Some(self.bounds.end_ms);
                    Ok(None)
                }
                Ok(storage::CursorNext::BeforeNext) => {
                    Err(StorageError::Invalid("opening cursor returned BEFORE_NEXT"))
                }
                Err(error) => Err(error),
            }
        };
        // Publish the post-call owner snapshot before borrowing the returned point view.
        *snapshot = self.owner.resources();
        let Some(()) = result? else {
            return Ok(None);
        };
        Ok(Some(SamplePage {
            samples: self.page_samples(),
            resources: *snapshot,
        }))
    }
}

impl Drop for Cursor<'_> {
    fn drop(&mut self) {
        self.invalidate();
    }
}

/// Temporary frozen comparison adapter over ABI5 points. It owns no sample timeline.
impl storage::SampleCursor for Cursor<'_> {
    type Owner = storage::TrackResources;
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn max_page_samples(&self) -> usize {
        1
    }
    fn current_page(&self) -> Option<PageSamples<'_>> {
        self.point.valid.then(|| self.page_samples())
    }
    fn seek(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError> {
        let target = time_ms.max(self.bounds.start_ms);
        if self.to.is_some_and(|to| target <= to) {
            self.window_impl(target, control)?;
            self.replay = true;
            self.replay_done = false;
            return Ok(());
        }
        self.replay = false;
        self.replay_done = false;
        let through = target.saturating_sub(1);
        let callback = checked::Callback::new(control, self.owner.provider.account);
        while self.to.is_none_or(|to| to < through) {
            match self.next_impl::<false>(through, &callback, None)? {
                storage::CursorNext::Point(point) => self.to = Some(point.sample.time_ms),
                storage::CursorNext::BeforeNext => {
                    self.to = Some(through);
                    break;
                }
                storage::CursorNext::End => {
                    self.to = Some(self.bounds.end_ms);
                    break;
                }
            }
        }
        Ok(())
    }
    fn next(
        &mut self,
        control: &Control,
        snapshot: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        let callback = checked::Callback::new(control, self.owner.provider.account);
        self.frozen_next(&callback, snapshot, None)
    }
    #[cfg(any(test, feature = "qualification"))]
    fn next_with(
        &mut self,
        row: &mut crate::point::Row,
        snapshot: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        self.frozen_next(&row.callback, snapshot, Some(row))
    }
}

impl storage::VectorCursor for Cursor<'_> {
    type Owner = storage::TrackResources;
    fn resources(&self) -> ProviderResources {
        self.owner.resources()
    }
    fn next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        let callback = checked::Callback::new(control, self.owner.provider.account);
        self.next_impl::<false>(until_ms, &callback, None)
    }
    // Return the active variant directly in the slot borrowed by the forward scan.
    #[inline(never)]
    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::point::Row,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        #[cfg(feature = "netdata-provider")]
        if let Some(next) = self.owner.provider.next_scalar {
            self.invalidate();
            let mut scalar = Scalar::default();
            let mut error = types::Bytes::default();
            // Both the output and the optional release acknowledgement expire on return.
            let status = unsafe {
                next(
                    self.owner.handle,
                    until_ms,
                    row.callback.as_ptr(),
                    row.callback.release_slot(),
                    &mut scalar,
                    &mut error,
                )
            };
            if status != types::OK {
                return self.point_status::<false>(status, error);
            }
            Self::credit_point(&row.callback, Some(row));
            return Ok(storage::CursorNext::Point(crate::point::Point {
                sample: SampleRef {
                    time_ms: scalar.time_ms,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(f64::from_bits(scalar.bits)),
                },
                rollup_interval_s: 0,
            }));
        }
        self.next_typed_with(until_ms, row)
    }
    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError> {
        let callback = checked::Callback::new(control, self.owner.provider.account);
        self.release_impl(from_ms, &callback)
    }
    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::point::Row,
    ) -> Result<(), StorageError> {
        self.release_impl(from_ms, &row.callback)
    }
    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.window_impl(first_ms, control)
    }
    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        let callback = checked::Callback::new(control, self.owner.provider.account);
        self.next_impl::<true>(until_ms, &callback, None)
    }
    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::point::Row,
    ) -> Result<storage::CursorNext<'_>, StorageError> {
        self.next_impl::<true>(until_ms, &row.callback, Some(row))
    }
}

unsafe fn spans<'a>(
    value: types::SpanArray,
) -> Result<Option<&'a [crate::histogram::Span]>, Invalid> {
    unsafe { checked::optional(value.data, value.len, value.present, value.reserved) }
}
unsafe fn floats<'a>(value: types::F64Array) -> Result<Option<&'a [f64]>, Invalid> {
    unsafe { checked::optional(value.data, value.len, value.present, value.reserved) }
}
unsafe fn integers<'a>(value: types::I64Array) -> Result<Option<&'a [i64]>, Invalid> {
    unsafe { checked::optional(value.data, value.len, value.present, value.reserved) }
}
pub(super) unsafe fn float_histogram<'a>(
    pointer: *const types::FloatHistogram,
    footprint: Option<&mut Footprint>,
) -> Result<FloatHistogramRef<'a>, Invalid> {
    let h = unsafe { checked::read(pointer) }?;
    let h = FloatHistogramRef {
        reset_hint: u8::try_from(h.reset_hint)
            .map_err(|_| Invalid("reset hint does not fit byte"))?,
        schema: h.schema,
        zero_threshold: f64::from_bits(h.zero_threshold_bits),
        zero_count: f64::from_bits(h.zero_count_bits),
        count: f64::from_bits(h.count_bits),
        sum: f64::from_bits(h.sum_bits),
        positive_spans: unsafe { spans(h.positive_spans) }?,
        negative_spans: unsafe { spans(h.negative_spans) }?,
        positive_buckets: unsafe { floats(h.positive_buckets) }?,
        negative_buckets: unsafe { floats(h.negative_buckets) }?,
        custom_values: unsafe { floats(h.custom_values) }?,
    };
    if let Some(footprint) = footprint {
        footprint.add(pointer, 1)?;
        footprint.add_slice(h.positive_spans)?;
        footprint.add_slice(h.negative_spans)?;
        footprint.add_slice(h.positive_buckets)?;
        footprint.add_slice(h.negative_buckets)?;
        footprint.add_slice(h.custom_values)?;
    }
    Ok(h)
}
unsafe fn histogram_value<'a>(
    value: types::Value,
    mut footprint: Option<&mut Footprint>,
) -> Result<SampleValueRef<'a>, Invalid> {
    Ok(match value.kind {
        types::VALUE_INTEGER_HISTOGRAM => {
            let pointer = unsafe { value.payload.integer_histogram };
            let h = unsafe { checked::read(pointer) }?;
            let h = IntegerHistogramRef {
                reset_hint: u8::try_from(h.reset_hint)
                    .map_err(|_| Invalid("reset hint does not fit byte"))?,
                schema: h.schema,
                zero_threshold: f64::from_bits(h.zero_threshold_bits),
                zero_count: h.zero_count,
                count: h.count,
                sum: f64::from_bits(h.sum_bits),
                positive_spans: unsafe { spans(h.positive_spans) }?,
                negative_spans: unsafe { spans(h.negative_spans) }?,
                positive_buckets: unsafe { integers(h.positive_buckets) }?,
                negative_buckets: unsafe { integers(h.negative_buckets) }?,
                custom_values: unsafe { floats(h.custom_values) }?,
            };
            if let Some(footprint) = &mut footprint {
                footprint.add(pointer, 1)?;
                footprint.add_slice(h.positive_spans)?;
                footprint.add_slice(h.negative_spans)?;
                footprint.add_slice(h.positive_buckets)?;
                footprint.add_slice(h.negative_buckets)?;
                footprint.add_slice(h.custom_values)?;
            }
            SampleValueRef::IntegerHistogram(h)
        }
        types::VALUE_FLOAT_HISTOGRAM => {
            let pointer = unsafe { value.payload.float_histogram };
            SampleValueRef::FloatHistogram(unsafe { float_histogram(pointer, footprint) }?)
        }
        _ => return Err(Invalid("invalid sample value tag")),
    })
}
