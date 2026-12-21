// SPDX-License-Identifier: GPL-3.0-or-later
//! The range of a selector at the C provider's cursor_open, the path of the Agent.
use super::*;

/// The values of the answer at one time, and the bounds of the cursors, sorted and without repeats.
unsafe fn answer(
    engine: *mut types::Engine,
    source: &[u8],
    time_ms: i64,
    span: Option<types::SelectorSpanCallback>,
) -> (Vec<f64>, Vec<(i64, i64)>) {
    unsafe {
        let query = compiled(engine, source);
        let mut fixture = Fixture::new();
        let mut table = fixture.table();
        table.series_selector_span = span;
        let mut result = ptr::null_mut();
        let mut report = ptr::null_mut();
        assert_eq!(
            netdata_promql_collect(
                query,
                &table,
                &instant(time_ms),
                ptr::null(),
                &mut result,
                &mut report
            ),
            types::OK
        );
        let mut info = types::ResultInfo::default();
        assert_eq!(netdata_promql_result_info(result, &mut info), types::OK);
        let values = (0..info.series_count)
            .map(|series| {
                let mut point = types::PointInfo::default();
                assert_eq!(
                    netdata_promql_result_point(result, series, 0, &mut point),
                    types::OK
                );
                assert_eq!(point.time_ms, time_ms);
                f64::from_bits(point.value_bits)
            })
            .collect();
        assert_eq!(netdata_promql_result_release(result), types::OK);
        assert_eq!(netdata_promql_report_release(report), types::OK);
        assert_eq!(netdata_promql_query_release(query), types::OK);
        assert_eq!(fixture.opened, fixture.closed);
        let mut bounds = fixture.cursor_bounds.take();
        bounds.sort_unstable();
        bounds.dedup();
        (values, bounds)
    }
}

#[test]
fn a_foreign_cursor_opens_with_the_range_of_its_selector() {
    unsafe extern "C" fn wide_records(_: *mut c_void) -> types::SelectorSpan {
        types::SelectorSpan {
            first_ms: 0,
            widest_ms: 500_000,
        }
    }
    unsafe {
        let engine = engine();
        let account = borrow::<Engine, _>(engine).unwrap().core.accounting.clone();
        // timestamp() looks up 9 s, and the range of its selector ends at 8 s.
        assert_eq!(
            answer(engine, b"timestamp(m @ 9 offset 1s) + m", 10_000, None),
            (vec![18.0], vec![(-291_999, 8000), (-289_999, 10_000)])
        );
        // A provider whose records are wider than the lookback is asked for its earlier records too.
        for (span, start_ms) in [
            (None, 100_001),
            (Some(wide_records as types::SelectorSpanCallback), 0),
        ] {
            assert_eq!(
                answer(engine, b"m", 400_000, span),
                (vec![], vec![(start_ms, 400_000)])
            );
        }
        assert_eq!(netdata_promql_engine_release(engine), types::OK);
        account.snapshot().assert_memory_released();
    }
}
