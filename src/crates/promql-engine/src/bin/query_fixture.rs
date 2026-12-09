// SPDX-License-Identifier: GPL-3.0-or-later
//! Test-only immutable snapshots; engine reads remain bounded borrowed pages.
use std::{collections::BTreeSet, io::{self, BufRead, Write}};

use netdata_promql_engine::{
    accounting::{MemoryKind, QueryObservations},
    annotations::{Annotations, Severity},
    evaluator::EvaluationError,
    execution::{
        CompileError, Engine, EngineOptions, ExecutionError, PreciseQueryRequest, QueryRequest,
        Timestamp,
    },
    frontend::ast::{MatchType, ParseError, ParserOptions, ValueType},
    result::{CollectedResult, OwnedValue},
    storage::{
        Control, CursorNext, LabelRef, PageSamples, Provider, ProviderDiagnosticRef,
        ProviderResources, QueryProvider, SampleCursor, SamplePage, SelectionRequest, Series,
        SeriesSelection, StorageError, TimeBounds, VectorCursor,
    },
    point::Point,
    value::{Sample, SampleValue},
};
use serde_json::{Value, json};

pub mod fixture_codec;
use fixture_codec::{
    Error, decoded_bytes, encoded_bytes, encoded_query_float_ref, float, integer, number,
};

struct FixtureSeries {
    labels: Vec<(Vec<u8>, Vec<u8>)>,
    points: Vec<Sample>,
}
struct FixtureProvider {
    id: String,
    series: Vec<FixtureSeries>,
    page_size: usize,
    faults: Vec<Fault>,
}
struct Fault {
    metric: Vec<u8>,
    series: Option<Vec<u8>>,
    set_error: Option<Vec<u8>>,
    iterator_error: Option<Vec<u8>>,
    warning: Option<Vec<u8>>,
    fail_at: i64,
    phase: Option<CursorFault>,
}
struct CursorFault {
    next_times: Vec<i64>,
    seek_targets: Vec<i64>,
    next_eof: bool,
    seek_eof: bool,
    message: Vec<u8>,
}
impl FixtureProvider {
    fn decode(request: &Value) -> Result<Self, Error> {
        let data = &request["dataset"];
        if data["schema_version"].as_u64() != Some(1) {
            return Err("invalid fixture dataset schema".into());
        }
        let mut series = Vec::new();
        for input in data["series"].as_array().ok_or("missing series")? {
            let mut labels = input["labels"]
                .as_array()
                .ok_or("missing labels")?
                .iter()
                .map(|label| {
                    Ok((
                        decoded_bytes(&label["name"])?,
                        decoded_bytes(&label["value"])?,
                    ))
                })
                .collect::<Result<Vec<_>, Error>>()?;
            labels.sort_by(|a, b| a.0.cmp(&b.0));
            if labels.iter().any(|label| label.0.is_empty())
                || labels.windows(2).any(|pair| pair[0].0 == pair[1].0)
            {
                return Err("invalid fixture labels".into());
            }
            let mut points = Vec::new();
            for point in input["points"].as_array().ok_or("missing points")? {
                let value = match point["kind"].as_str() {
                    Some("float") => SampleValue::Float(number(&point["float"])?),
                    Some("histogram") => {
                        SampleValue::IntegerHistogram(integer(&point["histogram"])?)
                    }
                    Some("float_histogram") => {
                        SampleValue::FloatHistogram(float(&point["float_histogram"])?)
                    }
                    _ => return Err("invalid fixture sample kind".into()),
                };
                points.push(Sample {
                    time_ms: point["time_ms"]
                        .as_i64()
                        .ok_or("invalid sample timestamp")?,
                    start_time_ms: point
                        .get("start_time_ms")
                        .map_or(Ok(0), |v| v.as_i64().ok_or("invalid start timestamp"))?,
                    value,
                });
            }
            if points
                .windows(2)
                .any(|pair| pair[0].time_ms >= pair[1].time_ms)
            {
                return Err("fixture timestamps are not strictly increasing".into());
            }
            series.push(FixtureSeries { labels, points });
        }
        let page_size = request["page_size"]
            .as_u64()
            .ok_or("missing page size")?
            .try_into()?;
        if page_size == 0 {
            return Err("fixture pages cannot be empty".into());
        }
        let mut faults = Vec::new();
        if let Some(input) = request.get("faults") {
            for (key, value) in input.as_object().ok_or("invalid fixture faults")? {
                let (metric, series) = key
                    .split_once('/')
                    .map_or((key.as_str(), None), |(metric, series)| {
                        (metric, Some(series.as_bytes().to_vec()))
                    });
                let bytes = |name| {
                    value
                        .get(name)
                        .map(|input| {
                            input
                                .as_str()
                                .map(|text| text.as_bytes().to_vec())
                                .ok_or("invalid fixture fault bytes")
                        })
                        .transpose()
                        .map(|bytes| bytes.filter(|bytes| !bytes.is_empty()))
                };
                faults.push(Fault {
                    metric: metric.as_bytes().to_vec(),
                    series,
                    set_error: bytes("set_error")?,
                    iterator_error: bytes("iterator_error")?,
                    warning: bytes("warning")?,
                    fail_at: value.get("fail_at").map_or(Ok(0), |input| {
                        input.as_i64().ok_or("invalid fixture fail timestamp")
                    })?,
                    phase: if let Some(message) = bytes("message")? {
                        let times = |name| {
                            value.get(name).map_or(Ok(Vec::new()), |input| {
                                input
                                    .as_array()
                                    .ok_or("invalid fixture cursor fault times")?
                                    .iter()
                                    .map(|item| {
                                        item.as_i64().ok_or("invalid fixture cursor fault time")
                                    })
                                    .collect::<Result<Vec<_>, _>>()
                            })
                        };
                        let flag = |name| {
                            value.get(name).map_or(Ok(false), |input| {
                                input.as_bool().ok_or("invalid fixture cursor fault flag")
                            })
                        };
                        Some(CursorFault {
                            next_times: times("next_times")?,
                            seek_targets: times("seek_targets")?,
                            next_eof: flag("next_eof")?,
                            seek_eof: flag("seek_eof")?,
                            message,
                        })
                    } else {
                        None
                    },
                });
            }
        }
        Ok(Self {
            id: request["dataset_id"]
                .as_str()
                .ok_or("missing dataset id")?
                .into(),
            series,
            page_size,
            faults,
        })
    }
}
struct FixtureQuery<'a>(&'a FixtureProvider);
struct FixtureSelection<'a> {
    provider: &'a FixtureProvider,
    index: usize,
    selector: &'a [u8],
    fault: Option<&'a Fault>,
}
struct FixtureHandle<'a> {
    series: &'a FixtureSeries,
    page_size: usize,
    fault: Option<&'a Fault>,
}
struct FixtureCursor<'a> {
    points: &'a [Sample],
    index: usize,
    #[cfg(feature = "qualification")]
    current: Option<usize>,
    page_size: usize,
    fault: Option<&'a Fault>,
    failed: Option<&'a [u8]>,
    seek_landing: bool,
}

/// Bounded-point owner. It retains page identities, never a decoded page array.
struct FixtureVector<'a> {
    points: &'a [Sample],
    page_size: usize,
    fault: Option<&'a Fault>,
    opening_end: i64,
    from_ms: i64,
    forward: usize,
    from: usize,
    to: Option<i64>,
    replay: usize,
    replay_first: i64,
    failed: Option<Vec<u8>>,
    pins: BTreeSet<usize>,
    loaded: Option<usize>,
}

impl FixtureVector<'_> {
    fn fail(&mut self, message: &[u8]) -> StorageError {
        self.failed = Some(message.to_vec());
        StorageError::Provider(message.to_vec().into())
    }

    fn point_fault(&mut self, index: usize) -> Result<(), StorageError> {
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        let Some(fault) = self.fault else {
            return Ok(());
        };
        let time_ms = self.points[index].time_ms;
        if let Some(message) = &fault.iterator_error
            && time_ms >= fault.fail_at
        {
            return Err(self.fail(message));
        }
        if let Some(phase) = &fault.phase
            && phase.next_times.contains(&time_ms)
        {
            return Err(self.fail(&phase.message));
        }
        Ok(())
    }

    fn operation_fault(&mut self, target: i64) -> Result<(), StorageError> {
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        let Some(phase) = self.fault.and_then(|fault| fault.phase.as_ref()) else {
            return Ok(());
        };
        if phase.seek_targets.contains(&target) || phase.seek_eof && target >= self.opening_end {
            return Err(self.fail(&phase.message));
        }
        Ok(())
    }

    fn touch(&mut self, index: usize) {
        let page = index / self.page_size;
        if self.loaded != Some(page) {
            self.pins.insert(page);
            self.loaded = Some(page);
        }
    }

    fn lower_bound(&self, time_ms: i64) -> usize {
        self.points.partition_point(|point| point.time_ms < time_ms)
    }

    fn trim(&mut self, from_ms: i64) {
        self.pins.retain(|page| {
            let last = ((page + 1) * self.page_size).min(self.points.len()) - 1;
            self.points[last].time_ms >= from_ms
        });
        self.loaded = self.loaded.filter(|page| self.pins.contains(page));
    }

    fn point(&self, index: usize) -> CursorNext<'_> {
        CursorNext::Point(Point {
            sample: self.points[index].as_ref(),
            rollup_interval_s: 0,
        })
    }
}
impl Provider for FixtureProvider {
    type Query<'a> = FixtureQuery<'a>;
    fn open(
        &self,
        _bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Query<'_>, StorageError> {
        control.check()?;
        Ok(FixtureQuery(self))
    }
}
impl QueryProvider for FixtureQuery<'_> {
    type Selection<'a>
        = FixtureSelection<'a>
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn open_temporary_float_bits(
        &self,
        request: netdata_promql_engine::storage::TemporaryFloatBitsRequest<'_>,
        control: &Control,
    ) -> Result<Option<netdata_promql_engine::storage::OwnedTemporary<'_>>, StorageError> {
        netdata_promql_engine::fixture_temporary_storage::open_store(request, control)
    }
    fn with_temporary_float_bits<R>(
        &self,
        request: netdata_promql_engine::storage::TemporaryFloatBitsRequest<'_>,
        control: &Control,
        visit: impl for<'a> FnOnce(&'a mut dyn netdata_promql_engine::storage::TemporaryFloatBits) -> R,
    ) -> Result<R, StorageError> {
        netdata_promql_engine::fixture_temporary_storage::with_store(request, control, visit)
    }
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        control.check()?;
        // Overscan metadata only; the engine authoritatively applies matchers and time bounds.
        let selector = request
            .matchers
            .iter()
            .flatten()
            .find(|matcher| matcher.name == b"__name__" && matcher.kind == MatchType::Equal)
            .map_or(b"selector".as_slice(), |matcher| matcher.value.as_ref());
        let selector = self
            .0
            .faults
            .iter()
            .find(|fault| fault.metric == selector)
            .map_or(b"selector".as_slice(), |fault| fault.metric.as_slice());
        let fault = self
            .0
            .faults
            .iter()
            .find(|fault| fault.metric == selector && fault.series.is_none());
        Ok(FixtureSelection {
            provider: self.0,
            index: 0,
            selector,
            fault,
        })
    }
}
impl<'a> SeriesSelection for FixtureSelection<'a> {
    type Owner = netdata_promql_engine::storage::TrackResources;
    type Series = FixtureHandle<'a>;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        control.check()?;
        let Some(series) = self.provider.series.get(self.index) else {
            if let Some(error) = self.fault.and_then(|fault| fault.set_error.as_ref()) {
                return Err(StorageError::Provider(error.clone().into()));
            }
            return Ok(None);
        };
        self.index += 1;
        let z = series
            .labels
            .iter()
            .find(|(name, _)| name == b"z")
            .map_or(b"".as_slice(), |(_, value)| value.as_slice());
        let fault = self
            .provider
            .faults
            .iter()
            .find(|fault| fault.metric == self.selector && fault.series.as_deref() == Some(z))
            .or(self.fault);
        Ok(Some(FixtureHandle {
            series,
            page_size: self.provider.page_size,
            fault,
        }))
    }
    fn diagnostic_count(&self) -> usize {
        usize::from(
            self.fault
                .and_then(|fault| fault.warning.as_ref())
                .is_some(),
        )
    }
    fn diagnostic<R>(
        &self,
        index: usize,
        visit: impl for<'b> FnOnce(ProviderDiagnosticRef<'b>) -> R,
    ) -> R {
        assert_eq!(index, 0);
        visit(ProviderDiagnosticRef {
            message: self
                .fault
                .and_then(|fault| fault.warning.as_deref())
                .expect("synthetic warning"),
            severity: Severity::Warning,
            position: None,
        })
    }
}
impl Series for FixtureHandle<'_> {
    type Owner = netdata_promql_engine::storage::TrackResources;
    type Cursor<'a>
        = FixtureCursor<'a>
    where
        Self: 'a;
    type Vector<'a>
        = FixtureVector<'a>
    where
        Self: 'a;
    fn label_count(&self) -> usize {
        self.series.labels.len()
    }
    fn label(&self, index: usize) -> LabelRef<'_> {
        let (name, value) = &self.series.labels[index];
        LabelRef { name, value }
    }
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError> {
        control.check()?;
        let points = &self.series.points;
        let start = points.partition_point(|p| p.time_ms < bounds.start_ms);
        let end = points.partition_point(|p| p.time_ms <= bounds.end_ms);
        Ok(FixtureCursor {
            points: &points[start..end.max(start)],
            index: 0,
            #[cfg(feature = "qualification")]
            current: None,
            page_size: self.page_size,
            fault: self.fault,
            failed: None,
            seek_landing: false,
        })
    }

    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        control.check()?;
        let points = &self.series.points;
        let start = points.partition_point(|point| point.time_ms < bounds.start_ms);
        Ok(FixtureVector {
            points,
            page_size: self.page_size,
            fault: self.fault,
            opening_end: bounds.end_ms,
            from_ms: bounds.start_ms,
            forward: start,
            from: start,
            to: None,
            replay: start,
            replay_first: bounds.start_ms,
            failed: None,
            pins: BTreeSet::new(),
            loaded: None,
        })
    }
}
impl SampleCursor for FixtureCursor<'_> {
    type Owner = netdata_promql_engine::storage::TrackResources;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn max_page_samples(&self) -> usize {
        self.page_size
    }
    #[cfg(feature = "qualification")]
    fn current_page(&self) -> Option<PageSamples<'_>> {
        self.current
            .map(|first| PageSamples::Samples(&self.points[first..self.index]))
    }
    fn seek(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError> {
        #[cfg(feature = "qualification")]
        {
            self.current = None;
        }
        control.check()?;
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        self.index = self.points.partition_point(|p| p.time_ms < time_ms);
        self.seek_landing = true;
        if let Some(fault) = self.fault.and_then(|fault| fault.phase.as_ref())
            && (fault.seek_targets.contains(&time_ms)
                || fault.seek_eof && self.index == self.points.len())
        {
            self.failed = Some(&fault.message);
            return Err(StorageError::Provider(fault.message.clone().into()));
        }
        Ok(())
    }
    fn next(
        &mut self,
        control: &Control,
        resources: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        #[cfg(feature = "qualification")]
        {
            self.current = None;
        }
        *resources = self.resources();
        control.check()?;
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        let seek_landing = std::mem::take(&mut self.seek_landing);
        if self.index == self.points.len() {
            if !seek_landing
                && let Some(fault) = self.fault.and_then(|fault| fault.phase.as_ref())
                && fault.next_eof
            {
                self.failed = Some(&fault.message);
                return Err(StorageError::Provider(fault.message.clone().into()));
            }
            return Ok(None);
        }
        let start = self.index;
        self.index = self.points.len().min(start.saturating_add(self.page_size));
        if let Some(fault) = self.fault.filter(|fault| fault.iterator_error.is_some()) {
            let good = self.points[start..self.index]
                .partition_point(|point| point.time_ms < fault.fail_at);
            self.index = start + good;
            if good == 0 {
                self.failed = fault.iterator_error.as_deref();
                return Err(StorageError::Provider(
                    fault
                        .iterator_error
                        .as_ref()
                        .expect("synthetic iterator error")
                        .clone()
                        .into(),
                ));
            }
        }
        if let Some(fault) = self.fault.and_then(|fault| fault.phase.as_ref())
            && let Some(offset) =
                self.points[start..self.index]
                    .iter()
                    .enumerate()
                    .position(|(offset, point)| {
                        !(seek_landing && offset == 0) && fault.next_times.contains(&point.time_ms)
                    })
        {
            self.index = start + offset;
            if offset == 0 {
                self.failed = Some(&fault.message);
                return Err(StorageError::Provider(fault.message.clone().into()));
            }
        }
        #[cfg(feature = "qualification")]
        {
            self.current = Some(start);
        }
        Ok(Some(SamplePage {
            samples: PageSamples::Samples(&self.points[start..self.index]),
            resources: *resources,
        }))
    }
}

impl VectorCursor for FixtureVector<'_> {
    type Owner = netdata_promql_engine::storage::TrackResources;

    fn resources(&self) -> ProviderResources {
        ProviderResources {
            held_bytes: size_of::<Self>() as u64,
            shared_cache_bytes: (self.pins.len() * self.page_size * size_of::<Sample>()) as u64,
        }
    }

    fn next(&mut self, until_ms: i64, _: &Control) -> Result<CursorNext<'_>, StorageError> {
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        let next_eof = self
            .fault
            .and_then(|fault| fault.phase.as_ref())
            .filter(|phase| phase.next_eof)
            .map(|phase| phase.message.clone());
        let Some(time_ms) = self.points.get(self.forward).map(|point| point.time_ms) else {
            return match next_eof {
                Some(message) => Err(self.fail(&message)),
                None => Ok(CursorNext::End),
            };
        };
        if time_ms > self.opening_end {
            return match next_eof {
                Some(message) => Err(self.fail(&message)),
                None => Ok(CursorNext::End),
            };
        }
        self.touch(self.forward);
        self.point_fault(self.forward)?;
        if time_ms > until_ms {
            return Ok(CursorNext::BeforeNext);
        }
        let index = self.forward;
        self.forward += 1;
        self.to = Some(time_ms);
        Ok(self.point(index))
    }

    fn release(&mut self, from_ms: i64, _: &Control) -> Result<(), StorageError> {
        self.operation_fault(from_ms)?;
        if from_ms < self.from_ms {
            return Ok(());
        }
        let target = self.lower_bound(from_ms);
        if self.to.is_none_or(|to| from_ms > to) {
            while self.forward < target {
                self.touch(self.forward);
                self.point_fault(self.forward)?;
                self.forward += 1;
            }
            self.to = Some(from_ms);
        } else {
            self.replay = self.from;
            while self.replay < target {
                self.touch(self.replay);
                self.point_fault(self.replay)?;
                self.replay += 1;
            }
        }
        self.from = target;
        self.from_ms = from_ms;
        self.replay = target;
        self.trim(from_ms);
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &Control) -> Result<(), StorageError> {
        self.operation_fault(first_ms)?;
        if first_ms < self.from_ms {
            return Err(StorageError::Invalid("replay before retained lower bound"));
        }
        self.replay = self.from;
        self.replay_first = first_ms;
        Ok(())
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        _: &Control,
    ) -> Result<CursorNext<'_>, StorageError> {
        if let Some(message) = &self.failed {
            return Err(StorageError::Provider(message.to_vec().into()));
        }
        let Some(to) = self.to else {
            return Ok(CursorNext::End);
        };
        while self.replay < self.points.len()
            && self.points[self.replay].time_ms < self.replay_first
        {
            self.touch(self.replay);
            self.point_fault(self.replay)?;
            self.replay += 1;
        }
        let Some(time_ms) = self.points.get(self.replay).map(|point| point.time_ms) else {
            return Ok(CursorNext::End);
        };
        if time_ms > to || time_ms > self.opening_end {
            return Ok(CursorNext::End);
        }
        self.touch(self.replay);
        self.point_fault(self.replay)?;
        if time_ms > until_ms {
            return Ok(CursorNext::End);
        }
        let index = self.replay;
        self.replay += 1;
        Ok(self.point(index))
    }
}

fn messages(annotations: &Annotations, severity: Severity) -> Vec<String> {
    let mut messages: Vec<_> = annotations
        .iter()
        .filter(|a| a.severity == severity)
        .map(|a| encoded_bytes(a.message))
        .collect();
    messages.sort();
    messages
}
fn result_rows(result: &CollectedResult) -> Vec<Value> {
    if let Some((time, value)) = result.scalar {
        return vec![
            json!({"labels": [], "points": [{"time_ms": time, "kind": "float", "float": format!("{:016x}", value.to_bits())}]}),
        ];
    }
    if let Some((time, value)) = &result.string {
        return vec![
            json!({"labels": [], "points": [{"time_ms": time, "kind": "string", "string": encoded_bytes(value)}]}),
        ];
    }
    result.series.iter().map(|row| {
        let labels: Vec<_> = row.labels.0.iter().map(|label| json!({"name": encoded_bytes(&label.name), "value": encoded_bytes(&label.value)})).collect();
        // The canonical Go codec sorts encoded points; engine append order stays observable separately.
        let mut ordered: Vec<_> = row.points.iter().collect();
        ordered.sort_unstable_by_key(|point| point.time_ms);
        let points: Vec<_> = ordered.into_iter().map(|point| match &point.value {
            OwnedValue::Float(value) => json!({"time_ms": point.time_ms, "kind": "float", "float": format!("{:016x}", value.to_bits())}),
            OwnedValue::Histogram(value) => json!({"time_ms": point.time_ms, "kind": "float_histogram", "float_histogram": encoded_query_float_ref(value.as_ref())}),
        }).collect();
        json!({"labels": labels, "points": points})
    }).collect()
}
fn observations(observed: &QueryObservations) -> Value {
    let bytes = |m: netdata_promql_engine::accounting::MemoryObservation| json!({"current": m.current, "peak": m.peak, "acquired": m.acquired, "released": m.released, "overflowed": m.overflowed});
    let memory: Vec<_> = observed.memory.iter().copied().map(bytes).collect();
    let references = |value: netdata_promql_engine::accounting::ReferenceObservation| json!({"current": value.current, "peak": value.peak, "acquired": value.acquired, "released": value.released, "overflowed": value.overflowed});
    let temporary = observed.temporary_storage;
    json!({"memory": memory, "cancellation_references": {"engine_owned": references(observed.cancellation_references.engine_owned), "external": references(observed.cancellation_references.external)}, "temporary_storage": {"extent": bytes(temporary.extent), "stores": references(temporary.stores), "read_calls": temporary.read_calls, "write_calls": temporary.write_calls, "read_bytes": temporary.read_bytes, "written_bytes": temporary.written_bytes, "counter_overflowed": temporary.counter_overflowed}, "samples_fetched": observed.samples_fetched, "work": observed.work, "provider_calls": observed.provider_calls, "output_samples": observed.output_samples, "elapsed_ns": observed.elapsed.as_nanos().to_string(), "counter_overflowed": observed.counter_overflowed})
}
fn failure(phase: &str, kind: &str, message: &[u8]) -> Value {
    json!({"phase": phase, "type": kind, "message": encoded_bytes(message)})
}
fn parse_failure(source: &[u8], errors: &[ParseError]) -> Value {
    let first = &errors[0];
    let position = if source.is_empty() {
        "unknown position".into()
    } else if first.span.start > source.len() {
        "invalid position".into()
    } else {
        let prefix = &source[..first.span.start];
        let line = 1 + prefix.iter().filter(|&&b| b == b'\n').count();
        let column = prefix
            .iter()
            .rposition(|&b| b == b'\n')
            .map_or(first.span.start + 1, |i| first.span.start - i);
        format!("{line}:{column}")
    };
    let mut message = format!("{position}: parse error: ").into_bytes();
    message.extend_from_slice(&first.message);
    let mut result = failure("construction", "parser.ParseErrors", &message);
    result["parse_errors"] = json!(errors.iter().map(|e| json!({"start": e.span.start, "end": e.span.end, "line_offset": 0, "message": encoded_bytes(&e.message)})).collect::<Vec<_>>());
    result
}
fn precise_request(request: &Value) -> Result<Option<PreciseQueryRequest>, Error> {
    let Some(precise) = request.get("precise") else {
        return Ok(None);
    };
    let timestamp = |value: &Value| -> Result<Timestamp, Error> {
        Ok(Timestamp {
            unix_seconds: value["unix_seconds"]
                .as_i64()
                .ok_or("invalid precise seconds")?,
            nanoseconds: value["nanoseconds"]
                .as_u64()
                .ok_or("invalid precise nanoseconds")?
                .try_into()?,
        })
    };
    let lookback_ns = precise["lookback_ns"]
        .as_i64()
        .ok_or("missing resolved precise lookback")?;
    Ok(Some(match request["mode"].as_str() {
        Some("instant") => PreciseQueryRequest::Instant {
            time: timestamp(&precise["start"])?,
            lookback_ns,
        },
        Some("range") => PreciseQueryRequest::Range {
            start: timestamp(&precise["start"])?,
            end: timestamp(&precise["end"])?,
            interval_ns: precise["interval_ns"]
                .as_i64()
                .ok_or("invalid precise interval")?,
            lookback_ns,
        },
        _ => return Err("unknown precise query mode".into()),
    }))
}
fn evaluate(provider: &FixtureProvider, request: &Value) -> Result<Value, Error> {
    let id = request["id"].as_str().ok_or("missing query id")?;
    if request["dataset_id"].as_str() != Some(&provider.id) {
        return Err("fixture dataset identity differs".into());
    }
    let source = decoded_bytes(&request["expression"])?;
    let profile = request["profile"].as_str().ok_or("missing profile")?;
    let extended = match profile {
        "server-default" => false,
        "upstream-tests" => true,
        _ => return Err("unknown fixture profile".into()),
    };
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: extended,
            binop_fill_modifiers: extended,
            extended_range_selectors: extended,
            duration_expressions: true,
        },
        lookback_ms: request
            .get("lookback_ms")
            .map_or(Ok(300_000), |v| v.as_i64().ok_or("invalid lookback"))?,
        no_step_subquery_interval_ms: request
            .get("subquery_step_ms")
            .map_or(Ok(60_000), |v| v.as_i64().ok_or("invalid no-step interval"))?,
        start_timestamps: extended,
        delayed_name_removal: request
            .get("delayed_name_removal")
            .map_or(Ok(extended), |v| {
                v.as_bool().ok_or("invalid delayed name removal")
            })?,
    };
    let query_request = match request["mode"].as_str() {
        Some("instant") => QueryRequest::Instant {
            time_ms: request
                .get("time_ms")
                .map_or(Ok(0), |v| v.as_i64().ok_or("invalid instant time"))?,
        },
        Some("range") => QueryRequest::Range {
            start_ms: request["start_ms"].as_i64().ok_or("invalid range start")?,
            end_ms: request["end_ms"].as_i64().ok_or("invalid range end")?,
            step_ms: request["step_ms"].as_i64().ok_or("invalid range step")?,
        },
        _ => return Err("unknown fixture query mode".into()),
    };
    let engine = Engine::default();
    let baseline = engine.accounting.snapshot();
    let control = Control::default();
    let mut result = json!({"id": id, "kind": "error", "rows": [], "warnings": [], "infos": []});
    let query = match engine.compile(&source, options, &control) {
        Ok(query) => query,
        Err(CompileError::Parse(errors)) => {
            result["error"] = parse_failure(&source, &errors);
            if request["op"].as_str() == Some("prepare") {
                result["error"]["phase"] = json!("parse");
                return Ok(json!({"id": id, "scope": {"error": result["error"]}}));
            }
            return Ok(json!({"id": id, "result": result}));
        }
        Err(error) => return Err(format!("fixture compilation failed: {error:?}").into()),
    };
    if request["op"].as_str() == Some("prepare") {
        let scope = match query.preparation_fixture(query_request, &control) {
            Ok(snapshot) => snapshot,
            Err(EvaluationError::Preparation(message)) => {
                json!({"error": failure("preprocess", "*errors.errorString", &message)})
            }
            Err(error) => return Err(format!("fixture preparation failed: {error:?}").into()),
        };
        return Ok(json!({"id": id, "scope": scope}));
    }
    if request["op"].as_str() == Some("select-plan") {
        let scope = query
            .selection_fixture(query_request, &control)
            .map_err(|error| format!("fixture selection projection failed: {error:?}"))?;
        return Ok(json!({"id": id, "scope": scope}));
    }
    if matches!(query_request, QueryRequest::Range { .. })
        && !matches!(query.value_type(), ValueType::Scalar | ValueType::Vector)
    {
        result["error"] = failure(
            "construction",
            "*errors.errorString",
            format!(
                "invalid expression type \"{}\" for range query, must be Scalar or instant Vector",
                query.value_type().diagnostic_name()
            )
            .as_bytes(),
        );
        return Ok(json!({"id": id, "result": result}));
    }
    let report = match (request.get("evaluator"), precise_request(request)?) {
        (None, Some(precise)) => query.collect_precise_reported(provider, precise, &control),
        (None, None) => query.collect_reported(provider, query_request, &control),
        #[cfg(feature = "qualification")]
        (Some(mode), None) if mode.as_str() == Some("streaming") => {
            query.collect_streaming_reported(provider, query_request, &control)
        }
        #[cfg(feature = "qualification")]
        (Some(mode), Some(precise)) if mode.as_str() == Some("streaming") => {
            query.collect_streaming_precise_reported(provider, precise, &control)
        }
        _ => return Err("unsupported evaluator or precision in fixture request".into()),
    };
    let observed = observations(&report.observations);
    result["warnings"] = json!(messages(&report.annotations, Severity::Warning));
    result["infos"] = json!(messages(&report.annotations, Severity::Info));
    let mut unsupported = None;
    match report.result {
        Ok(output) => {
            result["kind"] = json!(output.header.value_type.name());
            result["rows"] = json!(result_rows(&output));
        }
        Err(ExecutionError::Evaluation(EvaluationError::Unsupported(reason))) => {
            unsupported = Some(encoded_bytes(reason.as_bytes()));
        }
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(message))) => {
            result["error"] = failure("execution", "*errors.errorString", message.as_bytes());
        }
        Err(ExecutionError::Evaluation(EvaluationError::Preparation(message))) => {
            result["error"] = failure("construction", "*errors.errorString", &message);
        }
        Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) => {
            result["error"] = failure("execution", "*errors.errorString", &message);
        }
        Err(ExecutionError::Evaluation(EvaluationError::Regex(message))) => {
            result["error"] = failure("execution", "*syntax.Error", &message);
        }
        Err(ExecutionError::Evaluation(EvaluationError::Expansion(message))) => {
            result["error"] = failure("execution", "*fmt.wrapError", &message);
        }
        Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(message))) => {
            result["error"] = failure("execution", "*fmt.wrapError", &message);
        }
        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Runtime {
            wrapped,
            message,
        }))) => {
            result["error"] = failure(
                "execution",
                if wrapped {
                    "*fmt.wrapError"
                } else {
                    "*errors.errorString"
                },
                &message,
            );
        }
        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
            message,
        )))) => {
            result["error"] = failure("execution", "*errors.errorString", &message);
        }
        Err(error) => return Err(format!("fixture execution failed: {error:?}").into()),
    }
    drop(query);
    drop(report.annotations);
    // Owned output is projected and released before checking query-owned storage cleanup.
    let snapshot = engine.accounting.snapshot();
    if snapshot.active_executions != 0
        || snapshot.memory.iter().enumerate().any(|(index, m)| {
            index != MemoryKind::SharedCacheReference as usize
                && m.current != baseline.memory[index].current
        })
        || [
            snapshot.cancellation_references.engine_owned,
            snapshot.cancellation_references.external,
        ]
        .iter()
        .any(|reference| {
            reference.current != 0
                || reference.acquired != reference.released
                || reference.overflowed
        })
    {
        return Err("fixture query leaked an observed owner".into());
    }
    Ok(match unsupported {
        Some(reason) => json!({"id": id, "unsupported": reason, "observations": observed}),
        None => json!({"id": id, "result": result, "observations": observed}),
    })
}
fn main() -> Result<(), Error> {
    let mut out = io::BufWriter::new(io::stdout().lock());
    let mut provider = None;
    for line in io::stdin().lock().lines() {
        let request: Value = serde_json::from_str(&line?)?;
        let response = if request["op"].as_str() == Some("dataset") {
            let next = FixtureProvider::decode(&request)?;
            let response = json!({"dataset_id": next.id});
            provider = Some(next);
            response
        } else {
            evaluate(
                provider.as_ref().ok_or("no loaded fixture dataset")?,
                &request,
            )?
        };
        serde_json::to_writer(&mut out, &response)?;
        writeln!(out)?;
    }
    out.flush()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn vector_release_preserves_logical_bounds_across_sparse_gaps() {
        let points = [
            Sample {
                time_ms: 2_700_000,
                start_time_ms: 0,
                value: SampleValue::Float(1.0),
            },
            Sample {
                time_ms: 3_000_000,
                start_time_ms: 0,
                value: SampleValue::Float(2.0),
            },
        ];
        let control = Control::default();
        let mut cursor = FixtureVector {
            points: &points,
            page_size: 17,
            fault: None,
            opening_end: 3_000_000,
            from_ms: 2_700_000,
            forward: 0,
            from: 0,
            to: None,
            replay: 0,
            replay_first: 0,
            failed: None,
            pins: BTreeSet::new(),
            loaded: None,
        };
        cursor.release(2_700_001, &control).unwrap();
        assert_eq!((cursor.from_ms, cursor.from), (2_700_001, 1));
        cursor.release(2_940_001, &control).unwrap();
        assert_eq!((cursor.from_ms, cursor.from), (2_940_001, 1));
        cursor.release(2_800_001, &control).unwrap();
        assert_eq!((cursor.from_ms, cursor.from), (2_940_001, 1));
        assert!(matches!(
            cursor.window(2_800_001, &control),
            Err(StorageError::Invalid("replay before retained lower bound"))
        ));
        cursor.window(2_940_001, &control).unwrap();
        let CursorNext::Point(point) = cursor.next(3_000_000, &control).unwrap() else {
            panic!("retained successor was not delivered");
        };
        assert_eq!(point.sample.time_ms, 3_000_000);
    }
}
