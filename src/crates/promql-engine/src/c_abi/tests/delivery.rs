// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;

#[derive(Default)]
struct Delivery {
    calls: [Cell<usize>; 4],
    failed: usize,
    cancelled: usize,
    control: *const types::Control,
    cancel_status: Cell<u32>,
    borrowed_status: Cell<u32>,
    values: RefCell<Vec<(i64, u32, u64)>>,
    expected_labels: Option<Vec<types::Label>>,
    commit_observations: Cell<Option<types::QueryObservations>>,
    errors: RefCell<Vec<u8>>,
}
impl Delivery {
    fn table(&mut self) -> types::Output {
        types::Output {
            header: types::Header::of::<types::Output>(),
            context: (self as *mut Self).cast(),
            begin: Some(begin),
            chunk: Some(chunk),
            commit: Some(commit),
            abort: Some(abort),
        }
    }
    unsafe fn called(
        &self,
        index: usize,
        control: *const types::CallbackControl,
        error: *mut types::Bytes,
    ) -> u32 {
        self.calls[index - 1].set(self.calls[index - 1].get() + 1);
        let mut state = types::ControlState::default();
        self.borrowed_status
            .set(unsafe { netdata_promql_callback_control_state(control, &mut state) });
        if self.cancelled == index {
            self.cancel_status
                .set(unsafe { netdata_promql_control_cancel(self.control) });
        }
        if self.failed == index {
            let mut bytes = self.errors.borrow_mut();
            bytes.extend_from_slice(b"sink\0\xfffailure");
            unsafe { error.write(types::Bytes::of(&bytes)) };
            types::OUTPUT_ERROR
        } else {
            types::OK
        }
    }
}
unsafe fn delivery<'a>(context: *mut c_void) -> &'a Delivery {
    unsafe { &*context.cast::<Delivery>() }
}
unsafe extern "C" fn begin(
    context: *mut c_void,
    _: *const types::OutputHeader,
    control: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    unsafe { delivery(context).called(1, control, error) }
}
unsafe extern "C" fn chunk(
    context: *mut c_void,
    value: *const types::Chunk,
    control: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    let delivery = unsafe { delivery(context) };
    let value = unsafe { &*value };
    match value.kind {
        types::CHUNK_SCALAR => {
            let value = unsafe { value.payload.scalar };
            delivery.values.borrow_mut().push((
                value.time_ms,
                types::VALUE_FLOAT,
                value.value_bits,
            ));
        }
        types::CHUNK_SERIES => {
            let series = unsafe { value.payload.series };
            if let Some(expected) = &delivery.expected_labels {
                let labels = unsafe { checked::slice(series.labels.data, series.labels.len) };
                if !labels.is_ok_and(|labels| {
                    labels.len() == expected.len()
                        && labels.iter().zip(expected).all(|(a, b)| unsafe {
                            checked::bytes(a.name).ok() == checked::bytes(b.name).ok()
                                && checked::bytes(a.value).ok() == checked::bytes(b.value).ok()
                        })
                }) {
                    return types::OUTPUT_ERROR;
                }
            }
            for value in unsafe {
                std::slice::from_raw_parts(series.points.data, series.points.len as usize)
            } {
                delivery.values.borrow_mut().push((
                    value.time_ms,
                    value.value.kind,
                    if value.value.kind == types::VALUE_FLOAT {
                        unsafe { value.value.payload.float_bits }
                    } else {
                        0
                    },
                ));
            }
        }
        _ => (),
    }
    unsafe { delivery.called(2, control, error) }
}
unsafe extern "C" fn commit(
    context: *mut c_void,
    observations: *const types::QueryObservations,
    control: *const types::CallbackControl,
    error: *mut types::Bytes,
) -> u32 {
    let delivery = unsafe { delivery(context) };
    delivery
        .commit_observations
        .set(Some(unsafe { observations.read() }));
    unsafe { delivery.called(3, control, error) }
}
unsafe extern "C" fn abort(context: *mut c_void) {
    let delivery = unsafe { delivery(context) };
    delivery.calls[3].set(delivery.calls[3].get() + 1);
    // Returned error bytes expire at this callback, after the engine has retained them.
    delivery.errors.borrow_mut().fill(b'X');
    delivery.values.borrow_mut().clear();
}

#[test]
fn final_identity_requires_the_complete_optional_output_field() {
    use crate::model::result::{OutputError, OutputSink};
    use crate::storage::LabelRef;

    unsafe extern "C" fn identity(
        context: *mut c_void,
        source: u64,
        canonical: u64,
        labels: types::Labels,
        control: *const types::CallbackControl,
        error: *mut types::Bytes,
    ) -> u32 {
        let delivery = unsafe { delivery(context) };
        let mut state = types::ControlState::default();
        delivery
            .borrowed_status
            .set(unsafe { netdata_promql_callback_control_state(control, &mut state) });
        let Some(label) = (unsafe { labels.data.as_ref() }) else {
            return types::INVALID_ARGUMENT;
        };
        if (source, canonical, labels.len) != (101, 41, 1)
            || unsafe { checked::bytes(label.name) }.ok() != Some(&b"job"[..])
            || unsafe { checked::bytes(label.value) }.ok() != Some(&b"api"[..])
        {
            return types::INVALID_ARGUMENT;
        }
        unsafe { error.write(types::Bytes::of(b"disk full")) };
        delivery.failed as u32
    }

    let engine = crate::base::accounting::EngineAccounting::default();
    let account = engine.query();
    let control = CoreControl::default();
    let mut delivery = Delivery::default();
    let legacy = delivery.table();
    let short_size = size_of::<types::Output>();
    let full_size = size_of::<types::OutputWithIdentity>();
    // This first pointer addresses only the mandatory prefix, as in an existing binary.
    assert!(
        !unsafe { output::Sink::new(&legacy) }
            .unwrap()
            .supports_final_identity()
    );
    for (size, callback) in [
        (short_size, true),
        (full_size - 1, true),
        (full_size, false),
        (full_size, true),
    ] {
        let mut table = types::OutputWithIdentity {
            prefix: delivery.table(),
            final_identity: callback.then_some(identity),
        };
        table.prefix.header.struct_size = size as u32;
        let mut sink = unsafe { output::Sink::new(&table.prefix) }.unwrap();
        let supported = size == full_size && callback;
        assert_eq!(sink.supports_final_identity(), supported);
        for status in [
            types::OK,
            types::EVALUATION_ERROR,
            types::CANCELLED,
            types::DEADLINE,
            types::OUTPUT_ERROR,
        ] {
            delivery.failed = status as usize;
            let result = sink.final_identity(
                101,
                41,
                &[LabelRef {
                    name: b"job",
                    value: b"api",
                }],
                &control,
                &account,
            );
            if !supported {
                assert!(matches!(result, Err(OutputError::FinalIdentityUnavailable)));
            } else {
                assert_eq!(delivery.borrowed_status.get(), types::OK);
                match (status, result) {
                    (types::OK, Ok(()))
                    | (types::EVALUATION_ERROR, Err(OutputError::DuplicateSeries))
                    | (types::CANCELLED, Err(OutputError::Interrupted(Interrupted::Cancelled)))
                    | (types::DEADLINE, Err(OutputError::Interrupted(Interrupted::Deadline))) => (),
                    (types::OUTPUT_ERROR, Err(OutputError::Failure(message))) => {
                        assert_eq!(&*message, b"disk full")
                    }
                    (status, result) => {
                        panic!("unexpected callback result for {status}: {result:?}")
                    }
                }
            }
        }
        let aborts = delivery.calls[3].get();
        sink.abort();
        drop(sink);
        assert_eq!(delivery.calls[3].get(), aborts + 1);
    }
}

#[test]
fn foreign_output_preserves_errors_and_the_successful_commit_boundary() {
    for expression in [b"-0.0".as_slice(), b"m"] {
        for failure in 0..=3 {
            for cancellation in [false, true] {
                unsafe {
                    let engine = engine();
                    let query = compiled(engine, expression);
                    let mut token = ptr::null_mut();
                    assert_eq!(
                        netdata_promql_control_create(engine, ptr::null(), &mut token),
                        types::OK
                    );
                    let mut fixture = Fixture::new();
                    let provider = fixture.table();
                    let mut delivery = Delivery {
                        failed: failure,
                        cancelled: if cancellation {
                            if failure == 0 { 3 } else { failure }
                        } else {
                            0
                        },
                        control: token,
                        ..Delivery::default()
                    };
                    let output = delivery.table();
                    let mut report = ptr::null_mut();
                    assert_eq!(
                        netdata_promql_execute(
                            query,
                            &provider,
                            &instant(42),
                            token,
                            &output,
                            &mut report
                        ),
                        if failure == 0 {
                            types::OK
                        } else {
                            types::OUTPUT_ERROR
                        }
                    );
                    assert_eq!(delivery.borrowed_status.get(), types::OK);
                    if cancellation {
                        assert_eq!(delivery.cancel_status.get(), types::OK);
                    }
                    assert_eq!(delivery.calls[0].get(), 1);
                    assert_eq!(delivery.calls[1].get(), usize::from(failure != 1));
                    assert_eq!(
                        delivery.calls[2].get(),
                        usize::from(failure == 0 || failure == 3)
                    );
                    assert_eq!(delivery.calls[3].get(), usize::from(failure != 0));
                    let mut observations = types::QueryObservations::default();
                    assert_eq!(
                        netdata_promql_report_observations(report, &mut observations),
                        types::OK
                    );
                    if failure == 0 {
                        assert_eq!(
                            *delivery.values.borrow(),
                            [(
                                42,
                                types::VALUE_FLOAT,
                                if expression == b"m" {
                                    0
                                } else {
                                    (-0.0f64).to_bits()
                                }
                            )]
                        );
                        let committed = delivery.commit_observations.get().unwrap();
                        assert_eq!(committed.output_samples, 1);
                    } else {
                        let mut error = types::Error::default();
                        assert_eq!(
                            netdata_promql_report_error(report, 0, &mut error),
                            types::OK
                        );
                        assert_eq!(error.kind, 3);
                        assert_eq!(checked::bytes(error.message).unwrap(), b"sink\0\xfffailure");
                    }
                    for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
                        assert_eq!(opened.get(), closed.get());
                    }
                    assert_eq!(netdata_promql_control_release(token), types::OK);
                    assert_eq!(netdata_promql_query_release(query), types::OK);
                    assert_eq!(netdata_promql_engine_release(engine), types::OK);
                    drop(fixture);
                    drop(delivery);
                    assert_eq!(netdata_promql_report_release(report), types::OK);
                }
            }
        }
    }
}

#[test]
fn wide_projected_rows_check_deadlines_by_stride_and_preserve_every_label() {
    use crate::storage::{CONTROL_STRIDE, clock_reads};
    let names: Vec<_> = (0..2 * CONTROL_STRIDE)
        .map(|i| format!("zz{i:06}"))
        .collect();
    unsafe {
        let engine = engine();
        let query = compiled(engine, b"avg_over_time(m[1s])");
        let mut fixture = Fixture::new();
        fixture.labels.extend(names.iter().map(|name| types::Label {
            name: types::Bytes::of(name.as_bytes()),
            value: types::Bytes::of(b"v"),
        }));
        let mut delivery = Delivery {
            // avg_over_time drops __name__ and keeps zone and all zz* labels.
            expected_labels: Some(fixture.labels[1..].to_vec()),
            ..Delivery::default()
        };
        let options = types::ControlOptions {
            header: types::Header::of::<types::ControlOptions>(),
            deadline_present: 1,
            nanoseconds: 0,
            seconds: 3600,
        };
        let mut token = ptr::null_mut();
        assert_eq!(
            netdata_promql_control_create(engine, &options, &mut token),
            types::OK
        );
        let request = types::Request {
            kind: types::REQUEST_RANGE,
            end_ms: 4000,
            step_ms: 1000,
            ..instant(1000)
        };
        let mut report = ptr::null_mut();
        clock_reads::take();
        assert_eq!(
            netdata_promql_execute(
                query,
                &fixture.table(),
                &request,
                token,
                &delivery.table(),
                &mut report
            ),
            types::OK
        );
        let (clocks, checks) = clock_reads::take_both();
        // The input has one point per second, so each open-left window emits just that point.
        assert_eq!(
            *delivery.values.borrow(),
            [1, 2, 3, 4].map(|i| (1000 * i, types::VALUE_FLOAT, (i as f64).to_bits()))
        );
        let owned = |sites: &clock_reads::Sites, owner: &str| -> u64 {
            sites
                .iter()
                .filter(|((file, _), _)| file.ends_with(owner))
                .map(|(_, count)| count)
                .sum()
        };
        for owner in ["eval/execution/operators/mod.rs", "c_abi/output.rs"] {
            let (reads, checked) = (owned(&clocks, owner), owned(&checks, owner));
            // The owner still observes the deadline through full checks, which read the clock once
            // per CLOCK_CHECKS; reads stay within endpoint checks and two stride boundaries per row.
            assert!(
                checked > 0 && reads <= 4 * 8,
                "{owner} made {checked} deadline checks and {reads} reads"
            );
        }
        assert_eq!(netdata_promql_report_release(report), types::OK);
        assert_eq!(netdata_promql_control_release(token), types::OK);
        assert_eq!(netdata_promql_query_release(query), types::OK);
        assert_eq!(netdata_promql_engine_release(engine), types::OK);
    }
}

#[test]
fn cancellation_from_provisional_callbacks_aborts_exactly_once() {
    for stage in 1..=2 {
        unsafe {
            let engine = engine();
            let query = compiled(engine, b"m");
            let mut token = ptr::null_mut();
            assert_eq!(
                netdata_promql_control_create(engine, ptr::null(), &mut token),
                types::OK
            );
            let mut fixture = Fixture::new();
            let provider = fixture.table();
            let mut delivery = Delivery {
                cancelled: stage,
                control: token,
                ..Delivery::default()
            };
            let output = delivery.table();
            let mut report = ptr::null_mut();
            assert_eq!(
                netdata_promql_execute(
                    query,
                    &provider,
                    &instant(1000),
                    token,
                    &output,
                    &mut report
                ),
                types::CANCELLED
            );
            assert_eq!(delivery.calls[3].get(), 1);
            assert_eq!(delivery.calls[2].get(), 0);
            assert!(delivery.values.borrow().is_empty());
            for (opened, closed) in fixture.opened.iter().zip(&fixture.closed) {
                assert_eq!(opened.get(), closed.get());
            }
            assert_eq!(netdata_promql_report_release(report), types::OK);
            assert_eq!(netdata_promql_control_release(token), types::OK);
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
        }
    }
}

#[test]
fn valid_foreign_sink_aborts_even_when_later_shape_validation_fails() {
    unsafe {
        let mut delivery = Delivery::default();
        let output = delivery.table();
        let mut report = ptr::null_mut();
        assert_eq!(
            netdata_promql_execute(
                ptr::null(),
                ptr::null(),
                ptr::null(),
                ptr::null(),
                &output,
                &mut report
            ),
            types::INVALID_ARGUMENT
        );
        assert!(report.is_null());
        assert_eq!(
            delivery.calls.iter().map(Cell::get).collect::<Vec<_>>(),
            [0, 0, 0, 1]
        );
        let mut invalid = output;
        invalid.commit = None;
        assert_eq!(
            netdata_promql_execute(
                ptr::null(),
                ptr::null(),
                ptr::null(),
                ptr::null(),
                &invalid,
                &mut report
            ),
            types::INVALID_ARGUMENT
        );
        assert_eq!(delivery.calls[3].get(), 1);
    }
}

#[test]
fn a_query_that_fails_before_begin_calls_only_abort() {
    for case in 0..7 {
        unsafe {
            let engine = engine();
            let query = compiled(engine, if case == 6 { b"m[step()]" } else { b"m" });
            let mut fixture = Fixture::new();
            let mut provider = fixture.table();
            let mut delivery = Delivery::default();
            let output = delivery.table();
            let mut request = instant(1000);
            let mut token = ptr::null_mut();
            let mut control = ptr::null();
            let aligned = [0u64; 2];
            match case {
                1 => request.kind = u32::MAX,
                2 => {
                    control = aligned
                        .as_ptr()
                        .cast::<u8>()
                        .add(1)
                        .cast::<types::Control>()
                }
                3 => provider.header.abi_version = types::ABI_VERSION + 1,
                4 => {
                    assert_eq!(
                        netdata_promql_control_create(engine, ptr::null(), &mut token),
                        types::OK
                    );
                    assert_eq!(netdata_promql_control_cancel(token), types::OK);
                    control = token;
                }
                5 => {
                    request.kind = types::REQUEST_RANGE;
                    request.start_ms = 0;
                    request.end_ms = 1;
                    request.step_ms = 0;
                }
                _ => {}
            }
            let mut report = ptr::null_mut();
            assert_eq!(
                netdata_promql_execute(
                    query,
                    &provider,
                    if case == 0 { ptr::null() } else { &request },
                    control,
                    &output,
                    &mut report,
                ),
                match case {
                    0..=3 => types::INVALID_ARGUMENT,
                    4 => types::CANCELLED,
                    _ => types::EVALUATION_ERROR,
                },
                "case {case}"
            );
            assert_eq!(
                delivery.calls.iter().map(Cell::get).collect::<Vec<_>>(),
                [0, 0, 0, 1],
                "case {case}"
            );
            if !report.is_null() {
                assert_eq!(netdata_promql_report_release(report), types::OK);
            }
            if !token.is_null() {
                assert_eq!(netdata_promql_control_release(token), types::OK);
            }
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
        }
    }
}

#[test]
fn provider_errors_preserve_upstream_phase_precedence_and_scratch_lifetimes() {
    for stage in 1..=6 {
        for notes in [false, true] {
            unsafe {
                let engine = engine();
                // A matrix requires a physical seek; this instant lookup's seek is a no-op.
                let query = compiled(engine, if stage == 5 { b"m[1s]" } else { b"m" });
                let mut token = ptr::null_mut();
                assert_eq!(
                    netdata_promql_control_create(engine, ptr::null(), &mut token),
                    types::OK
                );
                let mut fixture = Fixture::new();
                fixture.failure = stage;
                fixture.cancel_stage = stage;
                fixture.cancellation = token;
                if notes && stage == 3 {
                    fixture.diagnostics.push(types::ProviderDiagnostic {
                        severity: 1,
                        message: types::Bytes::of(b"opaque\0\xffnote"),
                        ..types::ProviderDiagnostic::default()
                    });
                }
                let provider = fixture.table();
                let mut result = ptr::null_mut();
                let mut report = ptr::null_mut();
                let status = netdata_promql_collect(
                    query,
                    &provider,
                    &instant(1000),
                    token,
                    &mut result,
                    &mut report,
                );
                if stage == 2 {
                    assert_eq!(status, types::CANCELLED);
                } else {
                    assert_ne!(status, types::CANCELLED, "stage {stage}");
                }
                assert_ne!(status, types::OK, "stage {stage}");
                assert!(result.is_null());
                let mut error = types::Error::default();
                assert_eq!(
                    netdata_promql_report_error(report, 0, &mut error),
                    types::OK
                );
                if stage != 2 {
                    assert!(
                        checked::bytes(error.message)
                            .unwrap()
                            .ends_with(b"provider\0\xfffailure")
                    );
                }
                let mut count = 0;
                assert_eq!(
                    netdata_promql_report_annotation_count(report, &mut count),
                    types::OK
                );
                assert_eq!(count, u64::from(notes && stage == 3));
                if count != 0 {
                    let mut annotation = types::Annotation::default();
                    assert_eq!(
                        netdata_promql_report_annotation(report, 0, &mut annotation),
                        types::OK
                    );
                    assert_eq!((annotation.severity, annotation.position_present), (1, 0));
                    assert_eq!(
                        checked::bytes(annotation.raw_message).unwrap(),
                        b"opaque\0\xffnote"
                    );
                    assert_eq!(
                        checked::bytes(annotation.message).unwrap(),
                        b"opaque\0\xffnote"
                    );
                }
                assert_eq!(fixture.cancelled_status.get(), types::OK);
                assert_eq!(netdata_promql_query_release(query), types::OK);
                assert_eq!(netdata_promql_control_release(token), types::OK);
                assert_eq!(netdata_promql_engine_release(engine), types::OK);
                drop(fixture);
                if stage != 2 {
                    assert!(
                        checked::bytes(error.message)
                            .unwrap()
                            .ends_with(b"provider\0\xfffailure")
                    );
                }
                assert_eq!(netdata_promql_report_release(report), types::OK);
            }
        }
    }
}

#[test]
fn cancellation_at_selection_end_skips_the_terminal_diagnostic_roster() {
    let mut work = Vec::new();
    for count in [0, 16_384] {
        unsafe {
            let engine = engine();
            let query = compiled(engine, b"m");
            let mut token = ptr::null_mut();
            assert_eq!(
                netdata_promql_control_create(engine, ptr::null(), &mut token),
                types::OK
            );
            let mut fixture = Fixture::new();
            fixture.cancel_stage = 7;
            fixture.cancellation = token;
            fixture.diagnostics = (0..count)
                .map(|_| types::ProviderDiagnostic {
                    message: types::Bytes::of(b""),
                    severity: 0,
                    position_present: 0,
                    position: types::Position::default(),
                })
                .collect();
            let provider = fixture.table();
            let mut result = ptr::null_mut();
            let mut report = ptr::null_mut();
            assert_eq!(
                netdata_promql_collect(
                    query,
                    &provider,
                    &instant(1000),
                    token,
                    &mut result,
                    &mut report
                ),
                types::CANCELLED
            );
            assert!(result.is_null() && !report.is_null());
            assert_eq!(fixture.cancelled_status.get(), types::OK);
            let mut observations = types::QueryObservations::default();
            assert_eq!(
                netdata_promql_report_observations(report, &mut observations),
                types::OK
            );
            work.push(observations.work);
            for index in 0..4 {
                assert_eq!(fixture.opened[index].get(), fixture.closed[index].get());
            }
            assert_eq!(netdata_promql_report_release(report), types::OK);
            assert_eq!(netdata_promql_query_release(query), types::OK);
            assert_eq!(netdata_promql_control_release(token), types::OK);
            assert_eq!(netdata_promql_engine_release(engine), types::OK);
        }
    }
    assert_eq!(
        work[0], work[1],
        "a successful terminal callback cancellation must stop before diagnostic conversion"
    );
}

#[test]
fn execution_drops_labels_with_an_empty_value_from_a_foreign_provider() {
    // The C adapter lends its label slice to the row readers, so the drop must also reach that path.
    unsafe {
        let engine = engine();
        for (source, dropped) in [(&b"m"[..], 0), (b"avg_over_time(m[1s])", 1)] {
            let query = compiled(engine, source);
            let mut fixture = Fixture::new();
            let mut delivery = Delivery {
                expected_labels: Some(fixture.labels[dropped..].to_vec()),
                ..Delivery::default()
            };
            fixture.labels.push(types::Label {
                name: types::Bytes::of(b"zz"),
                value: types::Bytes::of(b""),
            });
            let mut report = ptr::null_mut();
            assert_eq!(
                netdata_promql_execute(
                    query,
                    &fixture.table(),
                    &instant(1000),
                    ptr::null(),
                    &delivery.table(),
                    &mut report
                ),
                types::OK
            );
            assert_eq!(delivery.values.borrow().len(), 1);
            assert_eq!(netdata_promql_report_release(report), types::OK);
            assert_eq!(netdata_promql_query_release(query), types::OK);
        }
        assert_eq!(netdata_promql_engine_release(engine), types::OK);
    }
}
