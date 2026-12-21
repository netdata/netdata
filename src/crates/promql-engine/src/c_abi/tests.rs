// SPDX-License-Identifier: GPL-3.0-or-later
use super::{getters::*, *};
use std::{
    cell::{Cell, RefCell},
    ffi::c_void,
    ptr,
};

mod allocations;
mod delivery;
mod discovery;
mod output_points;
mod ownership;
mod pages;
mod precision;
mod protocol;
mod selector_range;

struct Fixture {
    points: Vec<types::Sample>,
    labels: Vec<types::Label>,
    samples_returned: Cell<usize>,
    borrowed_before_mutation: RefCell<Vec<(u8, u64)>>,
    opened: [Cell<usize>; 4],
    closed: [Cell<usize>; 4],
    /// The bounds of every cursor, in the order of their openings.
    cursor_bounds: RefCell<Vec<(i64, i64)>>,
    failure: usize,
    cancel_stage: usize,
    cancellation: *const types::Control,
    cancelled_status: Cell<u32>,
    error_bytes: RefCell<Vec<u8>>,
    diagnostics: Vec<types::ProviderDiagnostic>,
    gates: Option<std::sync::Arc<(std::sync::Barrier, std::sync::Barrier)>>,
}
impl Fixture {
    fn new() -> Self {
        Self {
            points: (0..17)
                .map(|i| types::Sample {
                    time_ms: i * 1000,
                    start_time_ms: 0,
                    value: types::Value {
                        kind: types::VALUE_FLOAT,
                        reserved: 0,
                        payload: types::ValuePayload {
                            float_bits: (i as f64).to_bits(),
                        },
                    },
                })
                .collect(),
            labels: vec![
                types::Label {
                    name: types::Bytes::of(b"__name__"),
                    value: types::Bytes::of(b"m"),
                },
                types::Label {
                    name: types::Bytes::of(b"zone"),
                    value: types::Bytes::of(b"value\0\xff"),
                },
            ],
            samples_returned: Cell::new(0),
            borrowed_before_mutation: RefCell::new(Vec::new()),
            opened: std::array::from_fn(|_| Cell::new(0)),
            closed: std::array::from_fn(|_| Cell::new(0)),
            cursor_bounds: RefCell::new(Vec::new()),
            failure: 0,
            cancel_stage: 0,
            cancellation: ptr::null(),
            cancelled_status: Cell::new(types::OK),
            error_bytes: RefCell::new(Vec::new()),
            diagnostics: Vec::new(),
            gates: None,
        }
    }
    fn table(&mut self) -> types::Provider {
        types::Provider {
            header: types::Header::of::<types::Provider>(),
            context: (self as *mut Self).cast(),
            query_open: Some(query_open),
            query_close: Some(query_close),
            query_resources: Some(empty_resources),
            selection_open: Some(selection_open),
            selection_close: Some(selection_close),
            selection_resources: Some(selection_resources),
            selection_next: Some(selection_next),
            series_close: Some(series_close),
            series_resources: Some(empty_resources),
            cursor_open: Some(cursor_open),
            cursor_close: Some(cursor_close),
            cursor_resources: Some(cursor_resources),
            cursor_next: Some(cursor_next),
            cursor_release: Some(cursor_release),
            cursor_window: Some(cursor_window),
            cursor_window_next: Some(cursor_window_next),
            query_tier_plan: None,
            series_selector_span: None,
        }
    }
    fn opened(&self, index: usize) {
        self.opened[index].set(self.opened[index].get() + 1);
    }
    fn closed(&self, index: usize) {
        self.closed[index].set(self.closed[index].get() + 1);
    }
    fn cancel(&self, stage: usize) {
        if self.cancel_stage == stage {
            self.cancelled_status
                .set(unsafe { netdata_promql_control_cancel(self.cancellation) });
        }
    }
    fn invalidate_error(&self) {
        self.error_bytes.borrow_mut().fill(b'X');
    }
}
struct Cursor {
    bounds: types::Bounds,
    from_ms: i64,
    forward: usize,
    from: usize,
    to: Option<i64>,
    replay: usize,
    replay_first: i64,
}
impl Cursor {
    /// The engine asks a cursor for no time outside its opening bounds; a real provider can refuse one.
    fn within_opening(&self, time_ms: i64) -> bool {
        (self.bounds.start_ms..=self.bounds.end_ms).contains(&time_ms)
    }
}
unsafe fn fixture<'a>(context: *mut c_void) -> &'a Fixture {
    unsafe { &*context.cast::<Fixture>() }
}
unsafe fn failure(context: *mut c_void, stage: usize, error: *mut types::Bytes) -> bool {
    if unsafe { fixture(context) }.failure == stage {
        unsafe { fixture(context) }.cancel(stage);
        let fixture = unsafe { fixture(context) };
        let mut bytes = fixture.error_bytes.borrow_mut();
        bytes.clear();
        bytes.extend_from_slice(b"provider\0\xfffailure");
        unsafe { error.write(types::Bytes::of(&bytes)) };
        true
    } else {
        false
    }
}
unsafe extern "C" fn query_open(
    context: *mut c_void,
    _: types::Bounds,
    _: *const types::CallbackControl,
    out: *mut *mut c_void,
    error: *mut types::Bytes,
) -> u32 {
    unsafe { fixture(context) }.opened(0);
    if unsafe { failure(context, 1, error) } {
        return types::PROVIDER_ERROR;
    }
    if let Some(gates) = &unsafe { fixture(context) }.gates {
        gates.0.wait();
        gates.1.wait();
    }
    unsafe { out.write(ptr::null_mut()) };
    unsafe { fixture(context) }.cancel(1);
    types::OK
}
unsafe extern "C" fn query_close(
    context: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) {
    unsafe { fixture(context) }.closed(0);
}
unsafe extern "C" fn empty_resources(
    context: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) -> types::Resources {
    unsafe { fixture(context) }.invalidate_error();
    types::Resources::default()
}
unsafe extern "C" fn selection_open(
    context: *mut c_void,
    _: *mut c_void,
    _: *const types::SelectionRequest,
    _: *const types::CallbackControl,
    out: *mut *mut c_void,
    error: *mut types::Bytes,
) -> u32 {
    unsafe { fixture(context) }.opened(1);
    if unsafe { failure(context, 2, error) } {
        return types::PROVIDER_ERROR;
    }
    unsafe { out.write(Box::into_raw(Box::new(false)).cast()) };
    unsafe { fixture(context) }.cancel(2);
    types::OK
}
unsafe extern "C" fn selection_close(
    context: *mut c_void,
    value: *mut c_void,
    _: *const types::AccountingContext,
) {
    unsafe { fixture(context) }.closed(1);
    drop(unsafe { Box::from_raw(value.cast::<bool>()) });
}
unsafe extern "C" fn selection_resources(
    context: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) -> types::Resources {
    unsafe { fixture(context) }.invalidate_error();
    types::Resources {
        held_bytes: size_of::<bool>() as u64,
        shared_cache_bytes: 0,
    }
}
unsafe extern "C" fn selection_next(
    context: *mut c_void,
    value: *mut c_void,
    _: *const types::CallbackControl,
    out: *mut types::SeriesOpen,
    diagnostics: *mut types::ProviderDiagnostics,
    error: *mut types::Bytes,
) -> u32 {
    if unsafe { failure(context, 3, error) } {
        let fixture = unsafe { fixture(context) };
        unsafe {
            diagnostics.write(types::ProviderDiagnostics {
                data: fixture.diagnostics.as_ptr(),
                len: fixture.diagnostics.len() as u64,
            })
        };
        return types::PROVIDER_ERROR;
    }
    let sent = unsafe { &mut *value.cast::<bool>() };
    if *sent {
        let fixture = unsafe { fixture(context) };
        unsafe {
            diagnostics.write(types::ProviderDiagnostics {
                data: fixture.diagnostics.as_ptr(),
                len: fixture.diagnostics.len() as u64,
            })
        };
        fixture.cancel(7);
        return types::END;
    }
    *sent = true;
    let fixture = unsafe { fixture(context) };
    fixture.opened(2);
    unsafe {
        out.write(types::SeriesOpen {
            handle: ptr::null_mut(),
            labels: types::Labels {
                data: fixture.labels.as_ptr(),
                len: fixture.labels.len() as u64,
            },
        })
    };
    fixture.cancel(3);
    types::OK
}
unsafe extern "C" fn series_close(
    context: *mut c_void,
    _: *mut c_void,
    _: *const types::AccountingContext,
) {
    unsafe { fixture(context) }.closed(2);
}
unsafe extern "C" fn cursor_open(
    context: *mut c_void,
    _: *mut c_void,
    bounds: types::Bounds,
    _: *const types::CallbackControl,
    out: *mut types::CursorOpen,
    error: *mut types::Bytes,
) -> u32 {
    let fixture = unsafe { fixture(context) };
    fixture.opened(3);
    fixture
        .cursor_bounds
        .borrow_mut()
        .push((bounds.start_ms, bounds.end_ms));
    if unsafe { failure(context, 4, error) } {
        return types::PROVIDER_ERROR;
    }
    let start = unsafe { cursor_lower_bound(fixture, bounds.start_ms) };
    let cursor = Box::new(Cursor {
        bounds,
        from_ms: bounds.start_ms,
        forward: start,
        from: start,
        to: None,
        replay: start,
        replay_first: bounds.start_ms,
    });
    unsafe {
        out.write(types::CursorOpen {
            handle: Box::into_raw(cursor).cast(),
        })
    };
    fixture.cancel(4);
    types::OK
}
unsafe extern "C" fn cursor_close(
    context: *mut c_void,
    value: *mut c_void,
    _: *const types::AccountingContext,
) {
    unsafe { fixture(context) }.closed(3);
    drop(unsafe { Box::from_raw(value.cast::<Cursor>()) });
}
unsafe extern "C" fn cursor_resources(
    context: *mut c_void,
    value: *mut c_void,
    _: *const types::AccountingContext,
) -> types::Resources {
    unsafe { fixture(context) }.invalidate_error();
    let value = unsafe { &*value.cast::<Cursor>() };
    cursor_memory(value)
}
fn cursor_memory(_value: &Cursor) -> types::Resources {
    types::Resources {
        held_bytes: size_of::<Cursor>() as u64,
        shared_cache_bytes: 7,
    }
}
unsafe fn cursor_lower_bound(fixture: &Fixture, time_ms: i64) -> usize {
    fixture
        .points
        .partition_point(|point| point.time_ms < time_ms)
}

unsafe fn cursor_point(
    context: *mut c_void,
    value: *mut c_void,
    until_ms: i64,
    replay: bool,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    if unsafe { failure(context, 6, error) } {
        return types::PROVIDER_ERROR;
    }
    let fixture = unsafe { fixture(context) };
    let cursor = unsafe { &mut *value.cast::<Cursor>() };
    if !cursor.within_opening(until_ms) {
        return types::PROVIDER_ERROR;
    }
    if replay {
        if cursor.to.is_none() {
            return types::END;
        }
        while cursor.replay < fixture.points.len()
            && fixture.points[cursor.replay].time_ms < cursor.replay_first
        {
            cursor.replay += 1;
        }
        let Some(point) = fixture.points.get(cursor.replay) else {
            return types::END;
        };
        if point.time_ms > cursor.to.expect("checked replay bound") || point.time_ms > until_ms {
            return types::END;
        }
        cursor.replay += 1;
        fixture
            .samples_returned
            .set(fixture.samples_returned.get() + 1);
        unsafe {
            out.write(types::Point {
                sample: *point,
                rollup_interval_s: 0,
                reserved: 0,
            })
        };
        fixture.cancel(6);
        return types::OK;
    }
    let Some(point) = fixture.points.get(cursor.forward) else {
        return types::END;
    };
    if point.time_ms > cursor.bounds.end_ms {
        return types::END;
    }
    if point.time_ms > until_ms {
        return types::BEFORE_NEXT;
    }
    cursor.forward += 1;
    cursor.to = Some(point.time_ms);
    fixture
        .samples_returned
        .set(fixture.samples_returned.get() + 1);
    unsafe {
        out.write(types::Point {
            sample: *point,
            rollup_interval_s: 0,
            reserved: 0,
        })
    };
    fixture.cancel(6);
    types::OK
}

unsafe extern "C" fn cursor_next(
    context: *mut c_void,
    value: *mut c_void,
    until_ms: i64,
    _: *const types::CallbackControl,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    unsafe { cursor_point(context, value, until_ms, false, out, error) }
}

unsafe extern "C" fn cursor_window_next(
    context: *mut c_void,
    value: *mut c_void,
    until_ms: i64,
    _: *const types::CallbackControl,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    unsafe { cursor_point(context, value, until_ms, true, out, error) }
}

unsafe extern "C" fn cursor_release(
    context: *mut c_void,
    value: *mut c_void,
    from_ms: i64,
    _: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    if unsafe { failure(context, 5, error) } {
        return types::PROVIDER_ERROR;
    }
    let fixture = unsafe { fixture(context) };
    let cursor = unsafe { &mut *value.cast::<Cursor>() };
    // The release of everything is at one past the end.
    if from_ms < cursor.from_ms || from_ms > cursor.bounds.end_ms.saturating_add(1) {
        return types::PROVIDER_ERROR;
    }
    let target = unsafe { cursor_lower_bound(fixture, from_ms) };
    if cursor.to.is_none_or(|to| from_ms > to) {
        cursor.forward = cursor.forward.max(target);
        cursor.to = Some(from_ms);
    } else {
        cursor.replay = cursor.from;
        while cursor.replay < target {
            cursor.replay += 1;
        }
    }
    cursor.from = target;
    cursor.replay = target;
    cursor.from_ms = from_ms;
    fixture.cancel(5);
    types::OK
}

unsafe extern "C" fn cursor_window(
    context: *mut c_void,
    value: *mut c_void,
    first_ms: i64,
    _: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    if unsafe { failure(context, 5, error) } {
        return types::PROVIDER_ERROR;
    }
    let fixture = unsafe { fixture(context) };
    let cursor = unsafe { &mut *value.cast::<Cursor>() };
    if first_ms < cursor.from_ms || !cursor.within_opening(first_ms) {
        return types::PROVIDER_ERROR;
    }
    cursor.replay = cursor.from;
    cursor.replay_first = first_ms;
    fixture.cancel(5);
    types::OK
}

unsafe fn engine() -> *mut types::Engine {
    let mut value = ptr::null_mut();
    assert_eq!(
        unsafe { netdata_promql_engine_create(ptr::null(), &mut value) },
        types::OK
    );
    value
}
unsafe fn compiled(engine: *mut types::Engine, source: &[u8]) -> *mut types::Query {
    let mut query = ptr::null_mut();
    let mut report = ptr::null_mut();
    assert_eq!(
        unsafe {
            netdata_promql_compile(
                engine,
                types::Bytes::of(source),
                ptr::null(),
                &mut query,
                &mut report,
            )
        },
        types::OK
    );
    assert_eq!(unsafe { netdata_promql_report_release(report) }, types::OK);
    query
}
fn instant(time_ms: i64) -> types::Request {
    types::Request {
        header: types::Header::of::<types::Request>(),
        kind: types::REQUEST_INSTANT,
        start_ms: time_ms,
        ..types::Request::default()
    }
}

#[test]
fn paged_c_collection_outlives_all_foreign_and_plan_handles() {
    unsafe {
        let engine = engine();
        let accounting = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
        let query = compiled(engine, b"m[5s]");
        assert_eq!(netdata_promql_engine_release(engine), types::OK);
        let mut fixture = Fixture::new();
        let table = fixture.table();
        let mut result = ptr::null_mut();
        let mut report = ptr::null_mut();
        assert_eq!(
            netdata_promql_collect(
                query,
                &table,
                &instant(10_000),
                ptr::null(),
                &mut result,
                &mut report
            ),
            types::OK
        );
        for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
            assert!(opened.get() > 0);
            assert_eq!(opened.get(), closed.get());
        }
        let mut observations = types::QueryObservations::default();
        assert_eq!(
            netdata_promql_report_observations(report, &mut observations),
            types::OK
        );
        assert_eq!(
            observations.samples_fetched,
            fixture.samples_returned.get() as u64
        );
        assert_eq!(
            observations.memory[MemoryKind::BorrowedView as usize].current,
            0
        );
        // By-value float points expose no borrowed page view.
        assert_eq!(
            observations.memory[MemoryKind::BorrowedView as usize].peak,
            0
        );
        assert_eq!(netdata_promql_report_release(report), types::OK);
        assert_eq!(netdata_promql_query_release(query), types::OK);
        drop(fixture);
        let mut info = types::ResultInfo::default();
        assert_eq!(netdata_promql_result_info(result, &mut info), types::OK);
        assert_eq!(
            (info.header.value_type, info.series_count),
            (types::TYPE_MATRIX, 1)
        );
        let mut series = types::SeriesInfo::default();
        assert_eq!(
            netdata_promql_result_series_info(result, 0, &mut series),
            types::OK
        );
        assert_eq!((series.label_count, series.point_count), (2, 5));
        let mut label = types::Label::default();
        assert_eq!(
            netdata_promql_result_label(result, 0, 1, &mut label),
            types::OK
        );
        assert_eq!(checked::bytes(label.value).unwrap(), b"value\0\xff");
        for offset in 0..5 {
            let mut point = types::PointInfo::default();
            assert_eq!(
                netdata_promql_result_point(result, 0, offset, &mut point),
                types::OK
            );
            assert_eq!(
                (point.time_ms, point.value_kind, point.value_bits),
                (
                    (offset as i64 + 6) * 1000,
                    types::VALUE_FLOAT,
                    (offset as f64 + 6.0).to_bits()
                )
            );
        }
        assert_eq!(netdata_promql_result_release(result), types::OK);
        accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn foreign_failures_keep_bytes_and_close_only_successful_opens() {
    for stage in 1..=6 {
        unsafe {
            let engine = engine();
            let accounting = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
            // A matrix requires a physical seek; this instant lookup's seek is a no-op.
            let query = compiled(engine, if stage == 5 { b"m[1s]" } else { b"m" });
            let mut fixture = Fixture::new();
            fixture.failure = stage;
            let table = fixture.table();
            let mut result = ptr::null_mut();
            let mut report = ptr::null_mut();
            let status = netdata_promql_collect(
                query,
                &table,
                &instant(10_000),
                ptr::null(),
                &mut result,
                &mut report,
            );
            assert_ne!(status, types::OK, "stage {stage}");
            assert!(result.is_null());
            assert!(!report.is_null());
            let mut error = types::Error::default();
            assert_eq!(
                netdata_promql_report_error(report, 0, &mut error),
                types::OK
            );
            assert!(
                checked::bytes(error.message)
                    .unwrap()
                    .ends_with(b"provider\0\xfffailure")
            );
            for index in 0..4 {
                let failed = (stage == 1 && index == 0)
                    || (stage == 2 && index == 1)
                    || (stage == 4 && index == 3);
                assert_eq!(
                    fixture.opened[index].get(),
                    fixture.closed[index].get() + usize::from(failed),
                    "stage {stage}, owner {index}"
                );
            }
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
            drop(fixture);
            assert!(
                checked::bytes(error.message)
                    .unwrap()
                    .ends_with(b"provider\0\xfffailure")
            );
            assert_eq!(netdata_promql_report_release(report), types::OK);
            accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn prefixes_of_another_version_are_rejected_before_table_access() {
    #[repr(align(16))]
    struct Prefix(types::Header);
    // Only the 8-byte header exists: another version must be refused before anything past it is read.
    for version in [0, types::ABI_VERSION + 1] {
        let prefix = Prefix(types::Header {
            abi_version: version,
            struct_size: u32::MAX,
        });
        unsafe {
            let mut report = ptr::null_mut();
            assert_eq!(
                netdata_promql_execute(
                    ptr::null(),
                    ptr::null(),
                    ptr::null(),
                    ptr::null(),
                    (&prefix.0 as *const types::Header).cast(),
                    &mut report,
                ),
                types::INVALID_ARGUMENT
            );
            assert!(report.is_null());
            let engine = engine();
            let account = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
            let query = compiled(engine, b"m");
            let mut result = ptr::null_mut();
            assert_eq!(
                netdata_promql_collect(
                    query,
                    (&prefix.0 as *const types::Header).cast(),
                    &instant(3000),
                    ptr::null(),
                    &mut result,
                    &mut report,
                ),
                types::INVALID_ARGUMENT
            );
            assert!(result.is_null() && report.is_null());
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn provider_tables_of_another_version_or_a_short_size_are_rejected() {
    let engine = crate::base::accounting::EngineAccounting::default();
    let account = engine.query();
    #[repr(align(16))]
    struct Prefix(types::Header);
    for (version, size) in [
        (0, u32::MAX),
        (types::ABI_VERSION + 1, u32::MAX),
        (
            types::ABI_VERSION,
            (size_of::<types::Provider>() - size_of::<usize>()) as u32,
        ),
    ] {
        let prefix = Prefix(types::Header {
            abi_version: version,
            struct_size: size,
        });
        assert!(
            unsafe {
                provider::Provider::new((&prefix.0 as *const types::Header).cast(), &account)
            }
            .is_err()
        );
    }
    let mut fixture = Fixture::new();
    let table = fixture.table();
    assert!(unsafe { provider::Provider::new(&table, &account) }.is_ok());
    assert_eq!(fixture.opened[0].get(), 0);
    account.snapshot().assert_memory_released();
    drop(account);
    engine.snapshot().assert_memory_released();
}

#[test]
fn owned_and_borrowed_control_snapshots_preserve_status_and_remaining_time() {
    unsafe {
        let engine_value = engine();
        let core = borrow::<Engine, _>(engine_value).unwrap();
        let account = core.core.accounting.query();
        for cancelled in [false, true] {
            for deadline in [None, Some(0), Some(3600)] {
                let options = types::ControlOptions {
                    header: types::Header::of::<types::ControlOptions>(),
                    deadline_present: u32::from(deadline.is_some()),
                    nanoseconds: 0,
                    seconds: deadline.unwrap_or_default(),
                };
                let mut token = ptr::null_mut();
                assert_eq!(
                    netdata_promql_control_create(engine_value, &options, &mut token),
                    types::OK
                );
                if cancelled {
                    assert_eq!(netdata_promql_control_cancel(token), types::OK);
                }
                let callback =
                    checked::Callback::new(borrow::<CoreControl, _>(token).unwrap(), &account);
                let mut owned = types::ControlState::default();
                let mut borrowed = types::ControlState::default();
                assert_eq!(netdata_promql_control_state(token, &mut owned), types::OK);
                assert_eq!(
                    netdata_promql_callback_control_state(callback.as_ptr(), &mut borrowed),
                    types::OK
                );
                let expected = if cancelled {
                    types::CANCELLED
                } else if deadline == Some(0) {
                    types::DEADLINE
                } else {
                    types::OK
                };
                for state in [owned, borrowed] {
                    assert_eq!(
                        (state.status, state.deadline_present),
                        (expected, u32::from(deadline.is_some()))
                    );
                    assert_eq!(state.remaining.reserved, 0);
                    assert!(state.remaining.nanoseconds < 1_000_000_000);
                    let remaining = std::time::Duration::new(
                        state.remaining.seconds,
                        state.remaining.nanoseconds,
                    );
                    if deadline == Some(3600) {
                        assert!(remaining > std::time::Duration::ZERO);
                        assert!(remaining <= std::time::Duration::from_secs(3600));
                    } else {
                        assert_eq!(remaining, std::time::Duration::ZERO);
                    }
                }
                assert_eq!(netdata_promql_control_release(token), types::OK);
            }
        }
        drop(account);
        assert_eq!(netdata_promql_engine_release(engine_value), types::OK);
    }
}

#[test]
fn short_prefixes_and_invalid_deadlines_reject_before_full_access() {
    #[repr(align(16))]
    struct Prefix(types::Header);
    unsafe {
        let prefix = Prefix(types::Header {
            abi_version: types::ABI_VERSION,
            struct_size: size_of::<types::Header>() as u32,
        });
        let mut engine_value = ptr::null_mut();
        assert_eq!(
            netdata_promql_engine_create(
                (&prefix.0 as *const types::Header).cast(),
                &mut engine_value
            ),
            types::INVALID_ARGUMENT
        );
        assert!(engine_value.is_null());
        // Engine options of another version are refused before anything past the 8-byte header is read.
        for version in [0, types::ABI_VERSION + 1] {
            let prefix = Prefix(types::Header {
                abi_version: version,
                struct_size: u32::MAX,
            });
            let mut engine_value = ptr::null_mut();
            assert_eq!(
                netdata_promql_engine_create(
                    (&prefix.0 as *const types::Header).cast(),
                    &mut engine_value
                ),
                types::INVALID_ARGUMENT
            );
            assert!(engine_value.is_null());
        }
        let engine_value = engine();
        let mut token = ptr::null_mut();
        let mut options = types::ControlOptions {
            header: types::Header::of::<types::ControlOptions>(),
            deadline_present: 1,
            nanoseconds: 1_000_000_000,
            seconds: 0,
        };
        assert_eq!(
            netdata_promql_control_create(engine_value, &options, &mut token),
            types::INVALID_ARGUMENT
        );
        assert!(token.is_null());
        options.nanoseconds = 0;
        assert_eq!(
            netdata_promql_control_create(engine_value, &options, &mut token),
            types::OK
        );
        let mut state = types::ControlState::default();
        assert_eq!(netdata_promql_control_state(token, &mut state), types::OK);
        assert_eq!((state.status, state.deadline_present), (types::DEADLINE, 1));
        assert_eq!(netdata_promql_control_cancel(token), types::OK);
        assert_eq!(netdata_promql_control_state(token, &mut state), types::OK);
        assert_eq!(state.status, types::CANCELLED);
        assert_eq!(netdata_promql_control_release(token), types::OK);
        assert_eq!(netdata_promql_engine_release(engine_value), types::OK);
    }
}

export! {
fn netdata_promql_test_unwind(cleaned: *const Cell<u32>, entered: *mut u32) {
    struct Guard<'a>(&'a Cell<u32>);
    impl Drop for Guard<'_> {
        fn drop(&mut self) {
            self.0.set(self.0.get() + 1);
        }
    }
    struct Payload;
    impl Drop for Payload {
        fn drop(&mut self) {
            panic!("secondary payload drop");
        }
    }
    let _guard = Guard(unsafe { &*cleaned });
    unsafe { *entered = 1 };
    std::panic::panic_any(Payload)
}
}

#[test]
fn whole_export_containment_cleans_a_panicking_panic_payload() {
    let cleaned = Cell::new(0);
    let mut entered = 0;
    assert_eq!(
        unsafe { netdata_promql_test_unwind(&cleaned, &mut entered) },
        types::INTERNAL_ERROR
    );
    assert_eq!((entered, cleaned.get()), (1, 1));
    assert_eq!(unsafe { netdata_promql_abi_version() }, types::ABI_VERSION);
}
