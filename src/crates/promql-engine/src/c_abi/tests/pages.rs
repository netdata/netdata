// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;

unsafe fn observe_invalidation(
    context: *mut c_void,
    account: *const types::AccountingContext,
    kind: u8,
) {
    let account = unsafe { checked::accounting(account) }.unwrap();
    unsafe { fixture(context) }
        .borrowed_before_mutation
        .borrow_mut()
        .push((
            kind,
            account.snapshot().memory[MemoryKind::BorrowedView as usize].current,
        ));
}
unsafe extern "C" fn observed_point_next(
    context: *mut c_void,
    handle: *mut c_void,
    until_ms: i64,
    control: *const types::CallbackControl,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    let account = unsafe { checked::callback(control) }.unwrap().account;
    unsafe { observe_invalidation(context, checked::accounting_context(account), 1) };
    unsafe { cursor_next(context, handle, until_ms, control, out, error) }
}

unsafe extern "C" fn observed_point_window_next(
    context: *mut c_void,
    handle: *mut c_void,
    until_ms: i64,
    control: *const types::CallbackControl,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    let account = unsafe { checked::callback(control) }.unwrap().account;
    unsafe { observe_invalidation(context, checked::accounting_context(account), 2) };
    unsafe { cursor_window_next(context, handle, until_ms, control, out, error) }
}

unsafe extern "C" fn observed_point_window(
    context: *mut c_void,
    handle: *mut c_void,
    first_ms: i64,
    control: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    let account = unsafe { checked::callback(control) }.unwrap().account;
    unsafe { observe_invalidation(context, checked::accounting_context(account), 2) };
    unsafe { cursor_window(context, handle, first_ms, control, error) }
}

unsafe extern "C" fn observed_page_close(
    context: *mut c_void,
    handle: *mut c_void,
    account: *const types::AccountingContext,
) {
    unsafe { observe_invalidation(context, account, 3) };
    unsafe { cursor_close(context, handle, account) };
}

unsafe extern "C" fn invalid_shape_point_next(
    context: *mut c_void,
    handle: *mut c_void,
    until_ms: i64,
    control: *const types::CallbackControl,
    out: *mut types::Point,
    error: *mut types::Bytes,
) -> u32 {
    let status = unsafe { cursor_next(context, handle, until_ms, control, out, error) };
    if status == types::OK {
        // A nonzero reserved field is a shape violation; the same callback also cancels.
        unsafe { (*out).reserved = 1 };
        unsafe { fixture(context) }.cancel(6);
    }
    status
}

#[test]
fn foreign_point_shapes_precede_cancellation() {
    unsafe {
        let engine = engine();
        let query = compiled(engine, b"m");
        let mut token = ptr::null_mut();
        assert_eq!(
            netdata_promql_control_create(engine, ptr::null(), &mut token),
            types::OK
        );
        let mut fixture = Fixture::new();
        fixture.cancel_stage = 6;
        fixture.cancellation = token;
        let mut table = fixture.table();
        table.cursor_next = Some(invalid_shape_point_next);
        let mut result = ptr::null_mut();
        let mut report = ptr::null_mut();
        let status = netdata_promql_collect(
            query,
            &table,
            &instant(1000),
            token,
            &mut result,
            &mut report,
        );
        // The invalid point shape is reported before the cancellation raised by the same callback.
        assert_ne!(status, types::CANCELLED);
        assert!(result.is_null());
    }
}

#[test]
fn returned_c_points_are_counted_before_conversion_cancellation() {
    unsafe {
        let engine = engine();
        let query = compiled(engine, b"m");
        let mut token = ptr::null_mut();
        assert_eq!(
            netdata_promql_control_create(engine, ptr::null(), &mut token),
            types::OK
        );
        let mut fixture = Fixture::new();
        fixture.cancel_stage = 6;
        fixture.cancellation = token;
        let table = fixture.table();
        let mut result = ptr::null_mut();
        let mut report = ptr::null_mut();
        let status = netdata_promql_collect(
            query,
            &table,
            &instant(1000),
            token,
            &mut result,
            &mut report,
        );
        // The returned point is delivered and counted before the cancellation it raised is observed.
        assert!(fixture.samples_returned.get() >= 1);
        assert_eq!(status, types::CANCELLED);
    }
}

unsafe extern "C" fn observed_point_release(
    context: *mut c_void,
    handle: *mut c_void,
    from_ms: i64,
    control: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    let account = unsafe { checked::callback(control) }.unwrap().account;
    unsafe { observe_invalidation(context, checked::accounting_context(account), 4) };
    unsafe { cursor_release(context, handle, from_ms, control, error) }
}

#[test]
fn foreign_point_views_end_before_mutation_failure_and_unwind_close() {
    use crate::storage::{
        CursorNext, Provider, QueryProvider, Series, SeriesSelection, VectorCursor,
    };
    let spans = [types::Span {
        offset: 0,
        length: 2,
    }];
    let buckets = [1.0f64, 2.0];
    let histogram = types::FloatHistogram {
        count_bits: 3.0f64.to_bits(),
        sum_bits: 3.0f64.to_bits(),
        positive_spans: types::SpanArray {
            data: spans.as_ptr(),
            len: 1,
            present: 1,
            reserved: 0,
        },
        positive_buckets: types::F64Array {
            data: buckets.as_ptr(),
            len: 2,
            present: 1,
            reserved: 0,
        },
        ..types::FloatHistogram::default()
    };
    for mode in 0..3 {
        let accounting = crate::base::accounting::EngineAccounting::default();
        let account = accounting.query();
        let control = CoreControl::default();
        let mut fixture = Fixture::new();
        fixture.points = [0, 1000]
            .map(|time_ms| types::Sample {
                time_ms,
                start_time_ms: 0,
                value: types::Value {
                    kind: types::VALUE_FLOAT_HISTOGRAM,
                    reserved: 0,
                    payload: types::ValuePayload {
                        float_histogram: &histogram,
                    },
                },
            })
            .to_vec();
        let mut table = fixture.table();
        table.cursor_next = Some(observed_point_next);
        table.cursor_release = Some(observed_point_release);
        table.cursor_window = Some(observed_point_window);
        table.cursor_window_next = Some(observed_point_window_next);
        table.cursor_close = Some(observed_page_close);
        let provider = unsafe { provider::Provider::new(&table, &account) }.unwrap();
        let bounds = crate::storage::TimeBounds {
            start_ms: 0,
            end_ms: 1000,
        };
        let query = provider.open(bounds, &control).unwrap();
        let mut selection = query
            .select(
                crate::storage::SelectionRequest {
                    matchers: &[],
                    bounds,
                    hints: crate::storage::SelectionHints::default(),
                    accounting: Some(&account),
                },
                &control,
            )
            .unwrap();
        let series = selection.next(&control).unwrap().unwrap();
        drop(selection);
        let borrowed = || account.snapshot().memory[MemoryKind::BorrowedView as usize].current;
        if mode == 2 {
            let unwind = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                let mut cursor = series.vector_cursor(bounds, &control).unwrap();
                let next = cursor.next(1000, &control).unwrap();
                assert!(matches!(next, CursorNext::Point(point) if point.sample.time_ms == 0));
                assert!(borrowed() > 0);
                panic!("held point view unwind fixture");
            }));
            assert!(unwind.is_err());
        } else {
            let mut cursor = series.vector_cursor(bounds, &control).unwrap();
            let next = cursor.next(1000, &control).unwrap();
            assert!(matches!(next, CursorNext::Point(point) if point.sample.time_ms == 0));
            // The histogram view stays borrowed until the next cursor operation.
            assert!(borrowed() > 0);
            if mode == 1 {
                // Mutate through the foreign context token without invalidating its pointer provenance.
                unsafe { ptr::addr_of_mut!((*table.context.cast::<Fixture>()).failure).write(6) };
                assert!(cursor.next(1000, &control).is_err());
            } else {
                cursor.release(1, &control).unwrap();
                let next = cursor.next(1000, &control).unwrap();
                assert!(matches!(next, CursorNext::Point(point) if point.sample.time_ms == 1000));
                assert!(borrowed() > 0);
                cursor.window(1, &control).unwrap();
                let next = cursor.window_next(1000, &control).unwrap();
                assert!(matches!(next, CursorNext::Point(point) if point.sample.time_ms == 1000));
                assert!(borrowed() > 0);
            }
        }
        assert_eq!(borrowed(), 0);
        drop(series);
        drop(query);
        let observed = fixture.borrowed_before_mutation.borrow();
        assert_eq!(
            observed.iter().map(|(kind, _)| *kind).collect::<Vec<_>>(),
            match mode {
                0 => vec![1, 4, 1, 2, 2, 3],
                1 => vec![1, 1, 3],
                _ => vec![1, 3],
            }
        );
        assert!(observed.iter().all(|(_, bytes)| *bytes == 0));
        drop(observed);
        for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
            assert_eq!(opened.get(), closed.get());
        }
        account.snapshot().assert_memory_released();
    }
}

fn label_fixture(count: usize) -> Fixture {
    let names: &[&[u8]] = &[
        b"__name__",
        b"a",
        b"b",
        b"c",
        b"d",
        b"e",
        b"f",
        b"g",
        b"h",
        b"i",
        b"j",
        b"k",
        b"l",
        b"m",
        b"n",
        b"o",
        b"p",
    ];
    let mut fixture = Fixture::new();
    let metric = fixture.labels[0].value;
    let value = fixture.labels[1].value;
    fixture.labels = names[..count]
        .iter()
        .enumerate()
        .map(|(index, name)| types::Label {
            name: types::Bytes::of(name),
            value: if index == 0 { metric } else { value },
        })
        .collect();
    fixture
}

#[test]
fn adapted_label_descriptors_keep_no_growth_slack() {
    use crate::storage::{LabelRef, Provider, QueryProvider, Series, SeriesSelection};
    let mut observed = Vec::new();
    let mut checks = 0;
    for count in [0, 1, 3, 4, 5, 8, 9, 16, 17] {
        let engine = crate::base::accounting::EngineAccounting::default();
        let account = engine.query();
        let control = CoreControl::default();
        let mut fixture = label_fixture(count);
        let table = fixture.table();
        let provider = unsafe { provider::Provider::new(&table, &account) }.unwrap();
        let bounds = crate::storage::TimeBounds {
            start_ms: 0,
            end_ms: 1000,
        };
        let query = provider.open(bounds, &control).unwrap();
        let mut selection = query
            .select(
                crate::storage::SelectionRequest {
                    matchers: &[],
                    bounds,
                    hints: crate::storage::SelectionHints::default(),
                    accounting: Some(&account),
                },
                &control,
            )
            .unwrap();
        let before = account.snapshot();
        let series = selection.next(&control).unwrap().unwrap();
        let after = account.snapshot();
        let retained = after.memory[MemoryKind::Workspace as usize].current
            - before.memory[MemoryKind::Workspace as usize].current;
        drop(selection);
        assert_eq!(series.label_count(), count);
        for (index, label) in fixture.labels.iter().enumerate() {
            let expected = LabelRef {
                name: unsafe { checked::bytes(label.name) }.unwrap(),
                value: unsafe { checked::bytes(label.value) }.unwrap(),
            };
            let actual = series.label(index);
            assert_eq!(actual, expected);
            assert_eq!(actual.name.as_ptr(), expected.name.as_ptr());
            assert_eq!(actual.value.as_ptr(), expected.value.as_ptr());
            checks += 1;
        }
        assert_eq!(after.work - before.work, count as u64);
        drop(series);
        drop(query);
        for (index, (opened, closed)) in fixture.opened.iter().zip(&fixture.closed).enumerate() {
            assert_eq!(opened.get(), usize::from(index != 3));
            assert_eq!(opened.get(), closed.get());
        }
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
        println!(
            "{{\"label_count\":{count},\"retained_bytes\":{retained},\"slot_bytes\":{}}}",
            size_of::<LabelRef<'_>>()
        );
        observed.push((count, retained));
    }
    assert_eq!(checks, 63);
    println!(
        "{{\"complete_label_checks\":{checks},\"complete_series_checks\":{}}}",
        observed.len()
    );
    let expected: Vec<_> = observed
        .iter()
        .map(|&(count, _)| (count, (count * size_of::<LabelRef<'_>>()) as u64))
        .collect();
    assert_eq!(
        observed, expected,
        "known label count must not retain geometric slack"
    );
}

#[test]
fn adapted_label_descriptor_failures_preserve_growth_and_close_phases() {
    use crate::storage::{Interrupted, Provider, QueryProvider, SeriesSelection, StorageError};
    let mut cases = Vec::new();
    for index in [0, 4, 8] {
        for value in [false, true] {
            cases.push((9, Some((index, value)), None, false));
        }
    }
    for count in [0, 9] {
        cases.push((count, None, None, true));
    }
    for budget in [4, 8, 9] {
        cases.push((9, None, Some(budget), false));
    }
    for index in [3, 7, 8] {
        for value in [false, true] {
            cases.push((9, Some((index, value)), Some(index as u64 + 1), false));
        }
    }
    assert_eq!(cases.len(), 17);
    for (case, (count, bad, budget, prior)) in cases.into_iter().enumerate() {
        let engine = crate::base::accounting::EngineAccounting::default();
        let account = engine.query();
        let control = CoreControl::default();
        let mut fixture = label_fixture(count);
        if let Some((index, value)) = bad {
            let invalid = types::Bytes {
                data: ptr::null(),
                len: 1,
            };
            if value {
                fixture.labels[index].value = invalid;
            } else {
                fixture.labels[index].name = invalid;
            }
        }
        let table = fixture.table();
        let provider = unsafe { provider::Provider::new(&table, &account) }.unwrap();
        let bounds = crate::storage::TimeBounds {
            start_ms: 0,
            end_ms: 1000,
        };
        let query = provider.open(bounds, &control).unwrap();
        let mut selection = query
            .select(
                crate::storage::SelectionRequest {
                    matchers: &[],
                    bounds,
                    hints: crate::storage::SelectionHints::default(),
                    accounting: Some(&account),
                },
                &control,
            )
            .unwrap();
        if prior {
            control.cancellation.cancel();
        }
        let before = account.snapshot();
        let result = if let Some(budget) = budget {
            crate::testing::test_storage::interrupt_after_work(&account, &control, budget, || {
                selection.next(&control)
            })
        } else {
            selection.next(&control)
        };
        let error = result
            .err()
            .expect("expected metadata interruption or field error");
        if bad.is_some() {
            assert!(
                matches!(error, StorageError::Invalid("null or misaligned pointer")),
                "{error:?}"
            );
        } else {
            assert!(
                matches!(error, StorageError::Interrupted(Interrupted::Cancelled)),
                "{error:?}"
            );
        }
        let after = account.snapshot();
        // A failed conversion also closes the series through its accounted owner.
        let work = bad.map_or_else(|| budget.unwrap_or(0), |(index, _)| index as u64 + 1) + 1;
        assert_eq!(after.work - before.work, work);
        let memory = after.memory[MemoryKind::Workspace as usize];
        assert_eq!(
            memory.current,
            before.memory[MemoryKind::Workspace as usize].current
        );
        assert_eq!(
            memory.acquired - before.memory[MemoryKind::Workspace as usize].acquired,
            memory.released - before.memory[MemoryKind::Workspace as usize].released
        );
        drop(selection);
        drop(query);
        for (index, (opened, closed)) in fixture.opened.iter().zip(&fixture.closed).enumerate() {
            assert_eq!(opened.get(), usize::from(index != 3));
            assert_eq!(opened.get(), closed.get());
        }
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
        println!(
            "{{\"label_control_case\":{case},\"count\":{count},\"invalid\":{},\"work\":{work},\"acquired\":{},\"peak\":{}}}",
            bad.is_some(),
            memory.acquired,
            memory.peak
        );
    }
}

#[test]
fn source_histogram_formatter_errors_survive_foreign_and_plan_release() {
    let spans = [types::Span {
        offset: 0,
        length: 1,
    }];
    let buckets = [1.0f64];
    for (schema, expected) in [
        (
            9,
            &b"unexpected error: runtime error: index out of range [9] with length 9"[..],
        ),
        (
            i32::MIN,
            &b"unexpected error: runtime error: negative shift amount"[..],
        ),
    ] {
        for expression in [
            &b"count_values(\"v\",m)"[..],
            &b"histogram_stdvar(m)"[..],
            &b"histogram_quantile(.5,m)"[..],
            &b"histogram_fraction(0,1,m)"[..],
            &b"m </ 1"[..],
        ] {
            unsafe {
                let engine = engine();
                let accounting = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
                let query = compiled(engine, expression);
                let histogram = types::FloatHistogram {
                    schema,
                    count_bits: 1.0f64.to_bits(),
                    sum_bits: 1.0f64.to_bits(),
                    positive_spans: types::SpanArray {
                        data: spans.as_ptr(),
                        len: 1,
                        present: 1,
                        reserved: 0,
                    },
                    positive_buckets: types::F64Array {
                        data: buckets.as_ptr(),
                        len: 1,
                        present: 1,
                        reserved: 0,
                    },
                    ..types::FloatHistogram::default()
                };
                let mut fixture = Fixture::new();
                fixture.points = vec![types::Sample {
                    time_ms: 0,
                    start_time_ms: 0,
                    value: types::Value {
                        kind: types::VALUE_FLOAT_HISTOGRAM,
                        reserved: 0,
                        payload: types::ValuePayload {
                            float_histogram: &histogram,
                        },
                    },
                }];
                let table = fixture.table();
                let mut result = ptr::null_mut();
                let mut report = ptr::null_mut();
                assert_eq!(
                    netdata_promql_collect(
                        query,
                        &table,
                        &instant(0),
                        ptr::null(),
                        &mut result,
                        &mut report,
                    ),
                    types::EVALUATION_ERROR
                );
                assert!(result.is_null());
                assert!(!report.is_null());
                for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
                    assert!(opened.get() > 0);
                    assert_eq!(opened.get(), closed.get());
                }
                assert_eq!(netdata_promql_query_release(query), types::OK);
                assert_eq!(netdata_promql_engine_release(engine), types::OK);
                drop(fixture);
                let mut error = types::Error::default();
                assert_eq!(
                    netdata_promql_report_error(report, 0, &mut error),
                    types::OK
                );
                assert_eq!((error.kind, error.position_present), (6, 0));
                assert_eq!(checked::bytes(error.message).unwrap(), expected);
                assert_eq!(netdata_promql_report_release(report), types::OK);
                accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn successful_opens_close_after_invalid_nested_metadata() {
    for bad_labels in [true] {
        unsafe {
            let engine = engine();
            let account = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
            let query = compiled(engine, b"m");
            let mut fixture = Fixture::new();
            if bad_labels {
                fixture.labels[1].value = types::Bytes {
                    data: ptr::null(),
                    len: 1,
                };
            }
            let table = fixture.table();
            let mut result = ptr::null_mut();
            let mut report = ptr::null_mut();
            assert_ne!(
                netdata_promql_collect(
                    query,
                    &table,
                    &instant(1000),
                    ptr::null(),
                    &mut result,
                    &mut report
                ),
                types::OK
            );
            assert!(result.is_null());
            assert_eq!(fixture.opened[2].get(), 1);
            assert_eq!(fixture.opened[3].get(), usize::from(!bad_labels));
            let mut observed = types::QueryObservations::default();
            assert_eq!(
                netdata_promql_report_observations(report, &mut observed),
                types::OK
            );
            assert_eq!(observed.samples_fetched, 0);
            for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
                assert_eq!(opened.get(), closed.get());
            }
            assert_eq!(netdata_promql_report_release(report), types::OK);
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
            account.snapshot().assert_memory_released();
        }
    }
}
