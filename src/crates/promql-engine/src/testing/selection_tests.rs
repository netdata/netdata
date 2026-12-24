// SPDX-License-Identifier: GPL-3.0-or-later
//! Storage phase witnesses grounded in pinned populateSeries/checkAndExpandSeriesSet.
use crate::{
    eval::execution::{CompiledQuery, EngineOptions, ExecutionError, QueryRequest},
    plan::rules::EvaluationError,
    storage::{
        Control, LabelRef, Provider, QueryProvider, SelectionRequest, Series, SeriesSelection,
        StorageError, TimeBounds,
    },
    testing::test_storage::{FixtureHandle, FixtureProvider, FixtureQuery, FixtureSelection},
};
use std::cell::RefCell;

#[derive(Debug)]
enum Event {
    Open {
        start_ms: i64,
        end_ms: i64,
    },
    Select(Vec<u8>),
    Metadata {
        site: usize,
        index: usize,
    },
    Cursor {
        site: usize,
        index: usize,
        end_ms: i64,
    },
    SeriesClosed {
        site: usize,
        index: usize,
    },
    SelectionClosed(usize),
    QueryClosed,
}

struct Source {
    data: FixtureProvider,
    events: RefCell<Vec<Event>>,
    fail_select: Option<usize>,
    fail_metadata: Option<(usize, usize)>,
    fail_cursor: Option<(usize, usize)>,
    cancel_metadata: Option<(usize, usize)>,
}

impl Source {
    fn new() -> Self {
        let mut data = FixtureProvider::new(4, 1, 2);
        data.filter_selectors = true;
        for (series, name) in data.series.iter_mut().zip([b"m", b"n"]) {
            series.labels[0].1 = name.to_vec();
        }
        Self {
            data,
            events: RefCell::new(Vec::new()),
            fail_select: None,
            fail_metadata: None,
            fail_cursor: None,
            cancel_metadata: None,
        }
    }

    fn select_names(&self) -> Vec<Vec<u8>> {
        self.events
            .borrow()
            .iter()
            .filter_map(|event| match event {
                Event::Select(name) => Some(name.clone()),
                _ => None,
            })
            .collect()
    }

    fn assert_closed(&self) {
        self.data.assert_closed();
        let events = self.events.borrow();
        assert_eq!(
            events
                .iter()
                .filter(|event| matches!(event, Event::Open { .. }))
                .count(),
            1
        );
        assert_eq!(
            events
                .iter()
                .filter(|event| matches!(event, Event::QueryClosed))
                .count(),
            1
        );
        let selected = self.select_names().len();
        for site in 0..selected {
            let closed = events
                .iter()
                .filter(|event| matches!(event, Event::SelectionClosed(id) if *id == site))
                .count();
            assert_eq!(closed, usize::from(self.fail_select != Some(site)));
        }
    }
}

struct Query<'a> {
    source: &'a Source,
    inner: FixtureQuery<'a>,
}

struct Selection<'a> {
    source: &'a Source,
    inner: FixtureSelection<'a>,
    site: usize,
    index: usize,
}

struct Handle<'a> {
    source: &'a Source,
    inner: FixtureHandle<'a>,
    site: usize,
    index: usize,
}

impl Provider for Source {
    type Query<'a> = Query<'a>;

    fn open<'a>(
        &'a self,
        bounds: TimeBounds,
        control: &'a Control,
    ) -> Result<Self::Query<'a>, StorageError> {
        self.events.borrow_mut().push(Event::Open {
            start_ms: bounds.start_ms,
            end_ms: bounds.end_ms,
        });
        Ok(Query {
            source: self,
            inner: self.data.open(bounds, control)?,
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
    ) -> Result<Self::Selection<'_>, StorageError> {
        let name = request
            .matchers
            .iter()
            .flatten()
            .find(|matcher| matcher.name == b"__name__")
            .map_or(&b""[..], |matcher| &matcher.value);
        let site = self.source.select_names().len();
        self.source
            .events
            .borrow_mut()
            .push(Event::Select(name.to_vec()));
        if self.source.fail_select == Some(site) {
            let mut message = Vec::with_capacity(8192);
            message.extend_from_slice(b"source-a");
            return Err(StorageError::Provider(message));
        }
        Ok(Selection {
            source: self.source,
            inner: self.inner.select(request, control)?,
            site,
            index: 0,
        })
    }
}

impl<'a> SeriesSelection for Selection<'a> {
    type Series = Handle<'a>;

    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        self.source.events.borrow_mut().push(Event::Metadata {
            site: self.site,
            index: self.index,
        });
        if self.source.cancel_metadata == Some((self.site, self.index)) {
            control.cancellation.cancel();
        }
        if self.source.fail_metadata == Some((self.site, self.index)) {
            return Err(StorageError::Provider(b"metadata-failed".to_vec()));
        }
        let result = self.inner.next(control)?;
        let index = self.index;
        self.index += usize::from(result.is_some());
        Ok(result.map(|inner| Handle {
            source: self.source,
            inner,
            site: self.site,
            index,
        }))
    }
}

impl Series for Handle<'_> {
    type Vector<'a>
        = crate::testing::test_storage::GeneratedVector<'a>
    where
        Self: 'a;

    fn label_count(&self) -> usize {
        self.inner.label_count()
    }

    fn label(&self, index: usize) -> LabelRef<'_> {
        self.inner.label(index)
    }

    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        self.source.events.borrow_mut().push(Event::Cursor {
            site: self.site,
            index: self.index,
            end_ms: bounds.end_ms,
        });
        if self.source.fail_cursor == Some((self.site, self.index)) {
            return Err(StorageError::Provider(b"raw-failed".to_vec()));
        }
        self.inner.vector_cursor(bounds, control)
    }
}

impl Drop for Handle<'_> {
    fn drop(&mut self) {
        self.source.events.borrow_mut().push(Event::SeriesClosed {
            site: self.site,
            index: self.index,
        });
    }
}

impl Drop for Selection<'_> {
    fn drop(&mut self) {
        self.source
            .events
            .borrow_mut()
            .push(Event::SelectionClosed(self.site));
    }
}

impl Drop for Query<'_> {
    fn drop(&mut self) {
        self.source.events.borrow_mut().push(Event::QueryClosed);
    }
}

fn request() -> QueryRequest {
    QueryRequest::Range {
        start_ms: 1000,
        end_ms: 2000,
        step_ms: 1000,
    }
}

fn info_source() -> Source {
    let mut source = Source::new();
    source.data.series[1].labels = vec![
        (b"__name__".to_vec(), b"target_info".to_vec()),
        (b"data".to_vec(), b"enriched".to_vec()),
        (b"instance".to_vec(), b"0".to_vec()),
        (b"job".to_vec(), b"worker".to_vec()),
    ];
    source
}

fn info_options() -> EngineOptions {
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    options
}

#[test]
fn info_keeps_upfront_selector_syntax_without_expanding_it() {
    let mut source = info_source();
    source.fail_select = Some(1);
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"info(m,{__name__=\"target_info\",data=~\".*\"})",
        info_options(),
        &control,
    )
    .unwrap();
    let (result, _) = query.collect(&source, request(), &control).unwrap();
    assert_eq!(result.series.len(), 1);
    assert!(
        result.series[0]
            .labels
            .0
            .iter()
            .any(|label| label.name == b"data" && label.value == b"enriched")
    );
    assert_eq!(
        source.select_names(),
        [
            b"m".to_vec(),
            b"target_info".to_vec(),
            b"target_info".to_vec()
        ]
    );
    let events = source.events.borrow();
    assert!(!events.iter().any(|event| matches!(
        event,
        Event::Metadata { site: 1, .. } | Event::Cursor { site: 1, .. }
    )));
    let first_info_cursor = events
        .iter()
        .position(|event| matches!(event, Event::Cursor { site: 2, .. }))
        .unwrap();
    assert!(
        events[..first_info_cursor]
            .iter()
            .any(|event| matches!(event, Event::Metadata { site: 2, index: 1 }))
    );
    drop(events);
    source.assert_closed();
}

#[test]
fn info_implicit_failures_are_bare() {
    for failure in 0..3 {
        let mut source = info_source();
        let expected = match failure {
            0 => {
                source.fail_select = Some(1);
                &b"source-a"[..]
            }
            1 => {
                source.fail_metadata = Some((1, 0));
                &b"metadata-failed"[..]
            }
            _ => {
                source.fail_cursor = Some((1, 0));
                &b"raw-failed"[..]
            }
        };
        let control = Control::default();
        let query = CompiledQuery::compile(b"info(m)", info_options(), &control).unwrap();
        let report = query.collect_reported(&source, request(), &control);
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &bytes[..] == expected)
        );
        source.assert_closed();
    }
}

#[test]
fn info_metadata_cancellation_closes_the_provider() {
    let mut source = info_source();
    source.cancel_metadata = Some((1, 1));
    let control = Control::default();
    let query = CompiledQuery::compile(b"info(m)", info_options(), &control).unwrap();
    let report = query.collect_reported(&source, request(), &control);
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(
            EvaluationError::Interrupted(_)
                | EvaluationError::Storage(StorageError::Interrupted(_))
        ))
    ));
    assert!(
        !source
            .events
            .borrow()
            .iter()
            .any(|event| matches!(event, Event::Cursor { site: 1, .. }))
    );
    source.assert_closed();
}

#[test]
fn label_runtime_validation_precedes_child_expansion_but_follows_all_selects() {
    // Source functions.go:2483-2499 validates before ev.eval; populateSeries is upfront.
    let cases: &[(&[u8], bool)] = &[
        (b"label_replace(m+n,\"\",\"x\",\"id\",\"(\")", false),
        (b"label_replace(m,\"dst\",\"x\",\"id\",\"(\")+n", false),
        (b"m+label_replace(n,\"dst\",\"x\",\"id\",\"(\")", true),
    ];
    for (expression, left_expanded) in cases {
        let mut source = Source::new();
        source.fail_select = Some(1);
        let control = Control::default();
        let query = CompiledQuery::compile(expression, EngineOptions::default(), &control).unwrap();
        let report = query.collect_reported(&source, request(), &control);
        let Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) = &report.result
        else {
            panic!("expected label regex failure: {:?}", report.result)
        };
        assert_eq!(
            &message[..],
            b"invalid regular expression in label_replace(): ("
        );
        assert_eq!(source.select_names(), [b"m".to_vec(), b"n".to_vec()]);
        assert_eq!(
            source
                .events
                .borrow()
                .iter()
                .any(|event| matches!(event, Event::Metadata { site: 0, .. })),
            *left_expanded
        );
        assert!(
            !source
                .events
                .borrow()
                .iter()
                .any(|event| matches!(event, Event::Metadata { site: 1, .. }))
        );
        source.assert_closed();
    }
}

#[test]
fn label_projection_waits_for_late_child_failure_and_drops_pending_regex_on_cancel() {
    for cancelled in [false, true] {
        let mut source = Source::new();
        source.data.series[1].labels[0].1 = b"m".to_vec();
        if cancelled {
            source.cancel_metadata = Some((0, 1));
        } else {
            source.fail_cursor = Some((0, 1));
        }
        let control = Control::default();
        let query = CompiledQuery::compile(
            b"label_replace(m,\"instance\",\"\",\"instance\",\".*\")",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
        let report = query.collect_reported(&source, request(), &control);
        if cancelled {
            assert!(matches!(
                &report.result,
                Err(ExecutionError::Evaluation(
                    EvaluationError::Interrupted(_)
                        | EvaluationError::Storage(StorageError::Interrupted(_))
                ))
            ));
        } else {
            assert!(matches!(&report.result, Err(ExecutionError::Evaluation(
                EvaluationError::Storage(StorageError::Provider(message))
            )) if message == b"raw-failed"));
            assert!(source.events.borrow().iter().any(|event| matches!(
                event,
                Event::Cursor {
                    site: 0,
                    index: 0,
                    end_ms: 2000
                }
            )));
        }
        source.assert_closed();
    }
}

#[test]
fn selection_sites_open_in_syntax_order_before_metadata_and_only_once() {
    let source = Source::new();
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"sum(m)+scalar(last_over_time(n[1s]))",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let result = query.collect(&source, request(), &control).unwrap();
    drop(result);
    source.assert_closed();
    assert_eq!(source.select_names(), [b"m".to_vec(), b"n".to_vec()]);
    let events = source.events.borrow();
    let first_metadata = events
        .iter()
        .position(|event| matches!(event, Event::Metadata { .. }))
        .unwrap();
    assert_eq!(
        events[..first_metadata]
            .iter()
            .filter(|event| matches!(event, Event::Select(_)))
            .count(),
        2
    );
}

#[test]
fn identical_syntactic_selectors_keep_distinct_query_owned_sites() {
    let source = Source::new();
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"scalar(sum(m))+scalar(sum(m))",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let result = query.collect(&source, request(), &control).unwrap();
    drop(result);
    source.assert_closed();
    assert_eq!(source.select_names(), [b"m".to_vec(), b"m".to_vec()]);
}

#[test]
fn whole_selector_metadata_expands_before_any_raw_cursor() {
    let source = Source::new();
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"sum({__name__=~\"m|n\"})",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    let result = query
        .collect(&source, QueryRequest::Instant { time_ms: 1000 }, &control)
        .unwrap();
    drop(result);
    source.assert_closed();
    let events = source.events.borrow();
    let first_cursor = events
        .iter()
        .position(|event| {
            matches!(
                event,
                Event::Cursor {
                    site: 0,
                    index: 0,
                    ..
                }
            )
        })
        .unwrap();
    assert!(
        events[..first_cursor]
            .iter()
            .any(|event| matches!(event, Event::Metadata { site: 0, index: 2 }))
    );
}

#[test]
fn deferred_select_failure_still_opens_later_ast_sites() {
    let mut source = Source::new();
    source.fail_select = Some(0);
    let control = Control::default();
    let query =
        CompiledQuery::compile(b"sum(m)+scalar(sum(n))", EngineOptions::default(), &control)
            .unwrap();
    let result = query.collect(&source, request(), &control);
    assert!(result.is_err());
    drop(result);
    source.assert_closed();
    assert_eq!(source.select_names(), [b"m".to_vec(), b"n".to_vec()]);
}

#[test]
fn ordinary_raw_series_finish_steps_before_the_next_series_and_direct_clocks_keep_steps_first() {
    for expression in [
        "{__name__=~\"m|n\"}",
        "timestamp({__name__=~\"m|n\"})",
        "timestamp(({__name__=~\"m|n\"}))",
    ] {
        let source = Source::new();
        let control = Control::default();
        let query =
            CompiledQuery::compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
        drop(query.collect(&source, request(), &control).unwrap());
        source.assert_closed();
        let reads: Vec<_> = source
            .events
            .borrow()
            .iter()
            .filter_map(|event| match event {
                Event::Cursor {
                    site: 0,
                    index,
                    end_ms,
                } => Some((*index, *end_ms)),
                _ => None,
            })
            .collect();
        // Both matched series use one iterator across steps (engine.go:1888-1934,
        // 2722ff for timestamp). Their upper bound is the final 2s lookup.
        assert_eq!(reads, [(0, 2000), (1, 2000)], "{expression}");
        let events = source.events.borrow();
        let close = events
            .iter()
            .position(|event| matches!(event, Event::SelectionClosed(0)))
            .unwrap();
        for index in 0..2 {
            assert!(events[..close].iter().any(|event| matches!(event, Event::SeriesClosed { site: 0, index: value } if *value == index)));
        }
        assert!(matches!(events.last(), Some(Event::QueryClosed)));
    }
}

#[test]
fn original_query_bounds_reach_open_before_adjusted_lookup_clocks() {
    let source = Source::new();
    let control = Control::default();
    let query = CompiledQuery::compile(
        b"last_over_time(m[2s] offset 1s)",
        EngineOptions::default(),
        &control,
    )
    .unwrap();
    drop(query.collect(&source, request(), &control).unwrap());
    assert!(matches!(
        source.events.borrow()[0],
        Event::Open {
            start_ms: -1999,
            end_ms: 1000
        }
    ));
    source.assert_closed();
}

#[test]
fn a_failed_selection_keeps_only_the_warnings_of_earlier_arguments_of_its_call() {
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let smoothing = "double_exponential_smoothing(n[2s], scalar(quantile(2, m)), 0.5)";
    for (expression, site, fail_cursor, kept) in [
        ("scalar(quantile(2, m)) + scalar(n)", 1, false, 0),
        (smoothing, 0, false, 1),
        (smoothing, 0, true, 0),
    ] {
        let mut source = Source::new();
        if fail_cursor {
            source.fail_cursor = Some((site, 0));
        } else {
            source.fail_metadata = Some((site, 0));
        }
        let control = Control::default();
        let query = CompiledQuery::compile(expression.as_bytes(), options, &control).unwrap();
        let report =
            query.collect_reported(&source, QueryRequest::Instant { time_ms: 1000 }, &control);
        let expected = if fail_cursor {
            &b"raw-failed"[..]
        } else {
            b"expanding series: metadata-failed"
        };
        match &report.result {
            Err(ExecutionError::Evaluation(
                EvaluationError::Expansion(message)
                | EvaluationError::Storage(StorageError::Provider(message)),
            )) => assert_eq!(message, expected, "{expression}"),
            other => panic!("{expression}: {other:?}"),
        }
        assert_eq!(report.annotations.len(), kept, "{expression}");
        source.assert_closed();
    }
}

#[test]
fn deferred_errors_and_a_cancelled_partial_catalog_close_the_provider() {
    let mut source = Source::new();
    source.fail_select = Some(0);
    let control = Control::default();
    let query =
        CompiledQuery::compile(b"scalar(m)+scalar(n)", EngineOptions::default(), &control).unwrap();
    let report = query.collect_reported(&source, request(), &control);
    assert!(report.result.is_err());
    source.assert_closed();
    drop(report);

    let mut source = Source::new();
    source.cancel_metadata = Some((0, 1));
    let control = Control::default();
    let query =
        CompiledQuery::compile(b"{__name__=~\"m|n\"}", EngineOptions::default(), &control).unwrap();
    let report = query.collect_reported(&source, request(), &control);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(
            EvaluationError::Interrupted(_)
                | EvaluationError::Storage(StorageError::Interrupted(_))
        ))
    ));
    source.assert_closed();
}
