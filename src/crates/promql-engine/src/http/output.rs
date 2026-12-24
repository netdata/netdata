// SPDX-License-Identifier: GPL-3.0-or-later
//! The answer of `query` and `query_range`. The points of a series arrive over the whole evaluation, so they wait here,
//! as small as possible, until the evaluation ends.
use super::{
    Usage,
    json::{self, LabelKey, Notes, Writer, no_memory},
};
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    eval::execution::ExecutionError,
    frontend::ast::ValueType,
    histogram::{iterator::AllFloatBucketIterator, work::HistogramWork},
    model::{
        annotations::Severity,
        result::{OutputChunk, OutputHeader, OutputSink, OwnedValue, duplicate_series},
        value::{SampleRef, SampleValueRef},
    },
    plan::rules::EvaluationError,
    storage::{Control, ControlStride, Interrupted, LabelsRef},
};
use go_regex::quote::quoted;
use std::{
    io::Write,
    time::{Duration, Instant},
};

struct Point<T> {
    time_ms: i64,
    value: T,
}

struct Series {
    labels: Box<[u8]>,
    floats: Vec<Point<f64>>,
    /// JSON.
    histograms: Vec<Point<Box<[u8]>>>,
}

pub(super) struct Sink<'a> {
    writer: &'a mut Writer,
    /// 0 for none.
    limit: usize,
    /// The parameter `stats`.
    stats: &'a [u8],
    usage: &'a dyn Fn() -> Usage,
    control: &'a Control,
    account: &'a QueryAccounting,
    value_type: ValueType,
    /// JSON.
    scalar: Vec<u8>,
    series: Vec<Series>,
    /// The position in `series` + 1 for each series ID, 0 for none.
    positions: Vec<usize>,
    notes: Notes,
}

impl<'a> Sink<'a> {
    pub(super) fn new(
        writer: &'a mut Writer,
        limit: usize,
        stats: &'a [u8],
        usage: &'a dyn Fn() -> Usage,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Self {
        Self {
            writer,
            limit,
            stats,
            usage,
            control,
            account,
            value_type: ValueType::Invalid,
            scalar: Vec::new(),
            series: Vec::new(),
            positions: Vec::new(),
            notes: Notes::default(),
        }
    }

    fn position(&self, id: usize) -> Option<usize> {
        self.positions.get(id)?.checked_sub(1)
    }

    /// The labels of a known series are not looked at.
    fn series(&mut self, id: usize, labels: LabelsRef<'_>) -> &mut Series {
        let position = self.position(id).unwrap_or_else(|| {
            if self.positions.len() <= id {
                self.positions.resize(id + 1, 0);
            }
            self.series.push(Series {
                labels: LabelKey::encode(labels),
                floats: Vec::new(),
                histograms: Vec::new(),
            });
            self.positions[id] = self.series.len();
            self.series.len() - 1
        });
        &mut self.series[position]
    }

    fn write(&mut self, observations: &QueryObservations) -> Result<(), ExecutionError> {
        let matrix = self.value_type == ValueType::Matrix;
        let mut sorting = Duration::ZERO;
        if matrix && !self.series.is_empty() {
            let started = Instant::now();
            let stride = ControlStride::new(self.control);
            // Go's sort decides the order of equal label sets.
            go_std::sort::try_sort_by_with(
                &mut self.series,
                |a, b| Ok::<_, Interrupted>(a.labels.cmp(&b.labels)),
                || stride.step(),
            )?;
            sorting = started.elapsed();
        }

        let name = match self.value_type {
            ValueType::Scalar => "scalar",
            ValueType::Vector => "vector",
            ValueType::Matrix => "matrix",
            ValueType::String => "string",
            ValueType::Invalid => unreachable!("a compiled expression has a type"),
        };
        let _ = write!(
            self.writer.text,
            "{{\"status\":\"success\",\"data\":{{\"resultType\":\"{name}\",\"result\":"
        );
        if matches!(self.value_type, ValueType::Scalar | ValueType::String) {
            self.writer.text.append(&mut self.scalar);
        } else {
            if self.limit != 0 && self.limit < self.series.len() {
                self.series.truncate(self.limit);
                self.notes.truncated();
            }
            self.writer.text.push(b'[');
            for (index, series) in std::mem::take(&mut self.series).into_iter().enumerate() {
                if index != 0 {
                    self.writer.text.push(b',');
                }
                write_series(self.writer, series, matrix, self.control)?;
            }
            self.writer.text.push(b']');
        }

        // How long the end becomes is only known afterwards.
        let mut end = Vec::new();
        let text = &mut end;
        if !matches!(self.stats, b"" | b"true" | b"all") {
            let warning = format!(
                "value {} for parameter \"stats\" is deprecated and will be rejected in the next major release, use \"true\" or \"all\"",
                quoted(self.stats)
            );
            self.notes.warning(warning.as_bytes());
        }
        if !self.stats.is_empty() {
            statistics(text, observations, sorting);
            if self.stats == b"all" {
                resources(
                    text,
                    observations,
                    &(self.usage)(),
                    "evaluation-before-output-commit",
                );
            }
            text.push(b'}');
        }
        text.push(b'}');
        self.notes.write(text);
        text.push(b'}');
        self.writer.text.try_reserve(end.len()).map_err(no_memory)?;
        self.writer.text.append(&mut end);
        self.control.check()?;
        Ok(())
    }
}

impl OutputSink for Sink<'_> {
    fn begin(&mut self, header: OutputHeader) {
        self.value_type = header.value_type;
    }

    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), ExecutionError> {
        match chunk {
            OutputChunk::Annotations(annotations) => {
                for note in annotations.iter() {
                    match note.severity {
                        Severity::Info => self.notes.info(note.message),
                        Severity::Warning => self.notes.warning(note.message),
                    }
                }
            }
            OutputChunk::Scalar { time_ms, value } => {
                self.scalar.push(b'[');
                json::scalar_time(&mut self.scalar, time_ms);
                self.scalar.push(b',');
                json::scalar(&mut self.scalar, value);
                self.scalar.push(b']');
            }
            OutputChunk::String { time_ms, value } => {
                self.scalar.push(b'[');
                json::scalar_time(&mut self.scalar, time_ms);
                self.scalar.push(b',');
                json::string_result(&mut self.scalar, value);
                self.scalar.push(b']');
            }
            OutputChunk::Series {
                series_id,
                labels,
                points,
            } => {
                let account = self.account;
                let series = self.series(series_id, labels);
                for point in points {
                    let time_ms = point.time_ms;
                    match point.value {
                        SampleValueRef::Float(value) => {
                            push(&mut series.floats, Point { time_ms, value })?;
                        }
                        _ => {
                            let value = histogram(point, account)?;
                            push(&mut series.histograms, Point { time_ms, value })?;
                        }
                    }
                }
            }
        }
        Ok(())
    }

    fn final_identity(
        &mut self,
        source: usize,
        canonical: usize,
        labels: LabelsRef<'_>,
    ) -> Result<(), ExecutionError> {
        let position = |id| self.position(id).expect("a delivered series");
        let (source, target) = (position(source), position(canonical));
        if source == target {
            self.series[target].labels = LabelKey::encode(labels);
            return Ok(());
        }
        let floats = std::mem::take(&mut self.series[source].floats);
        let histograms = std::mem::take(&mut self.series[source].histograms);
        merge(&mut self.series[target].floats, floats)?;
        merge(&mut self.series[target].histograms, histograms)
    }

    fn commit(&mut self, observations: &QueryObservations) -> Result<(), ExecutionError> {
        // A series that was merged into another one has no points left.
        self.series
            .retain(|series| !series.floats.is_empty() || !series.histograms.is_empty());
        self.write(observations)
    }
}

fn push<T>(points: &mut Vec<Point<T>>, point: Point<T>) -> Result<(), ExecutionError> {
    points.try_reserve(1).map_err(no_memory)?;
    points.push(point);
    Ok(())
}

/// Merges two lists that are in the order of time.
fn merge<T>(target: &mut Vec<Point<T>>, source: Vec<Point<T>>) -> Result<(), ExecutionError> {
    let Some(first) = source.first() else {
        return Ok(());
    };
    let ordered = target
        .last()
        .is_none_or(|last| last.time_ms < first.time_ms);
    target.try_reserve(source.len()).map_err(no_memory)?;
    target.extend(source);
    if !ordered {
        // Two points of one time are an error, so their order does not matter, and this sort needs no memory.
        target.sort_unstable_by_key(|point| point.time_ms);
        if target
            .windows(2)
            .any(|pair| pair[0].time_ms == pair[1].time_ms)
        {
            return Err(duplicate_series());
        }
    }
    Ok(())
}

fn write_series(
    writer: &mut Writer,
    series: Series,
    matrix: bool,
    control: &Control,
) -> Result<(), ExecutionError> {
    writer.room(series.labels.len())?;
    writer.text.extend_from_slice(b"{\"metric\":");
    LabelKey::write(&series.labels, &mut writer.text);
    // An instant that has both kinds shows the histogram.
    let floats = if matrix || series.histograms.is_empty() {
        series.floats
    } else {
        Vec::new()
    };
    let float = |text: &mut Vec<u8>, point: &Point<f64>| {
        text.push(b'[');
        json::time(text, point.time_ms);
        text.push(b',');
        json::quoted_float(text, point.value);
        text.push(b']');
    };
    let histogram =
        |text: &mut Vec<u8>, point: &Point<Box<[u8]>>| text.extend_from_slice(&point.value);
    write_points(writer, "value", floats, matrix, control, float)?;
    write_points(
        writer,
        "histogram",
        series.histograms,
        matrix,
        control,
        histogram,
    )?;
    writer.text.push(b'}');
    Ok(())
}

fn write_points<T>(
    writer: &mut Writer,
    name: &str,
    points: Vec<Point<T>>,
    matrix: bool,
    control: &Control,
    write: impl Fn(&mut Vec<u8>, &Point<T>),
) -> Result<(), ExecutionError> {
    if points.is_empty() {
        return Ok(());
    }
    let _ = write!(writer.text, ",\"{name}{}\":", if matrix { "s" } else { "" });
    for (index, point) in points.into_iter().enumerate() {
        if matrix {
            writer.text.push(if index == 0 { b'[' } else { b',' });
        }
        write(&mut writer.text, &point);
        writer.step(control)?;
    }
    if matrix {
        writer.text.push(b']');
    }
    Ok(())
}

/// `[time,{"count":…,"sum":…,"buckets":[[boundaries,lower,upper,count],…]}]`, without the empty buckets.
fn histogram(
    sample: &SampleRef<'_>,
    account: &QueryAccounting,
) -> Result<Box<[u8]>, ExecutionError> {
    let work = HistogramWork::new(account);
    let converted;
    let histogram = match sample.value {
        SampleValueRef::FloatHistogram(histogram) => histogram,
        value => {
            converted = OwnedValue::copy_from_with(value, work);
            let SampleValueRef::FloatHistogram(histogram) = converted.as_ref() else {
                unreachable!("a histogram stays one");
            };
            histogram
        }
    };
    let mut text = Vec::new();
    text.push(b'[');
    json::time(&mut text, sample.time_ms);
    text.extend_from_slice(b",{\"count\":");
    json::quoted_float(&mut text, histogram.count);
    text.extend_from_slice(b",\"sum\":");
    json::quoted_float(&mut text, histogram.sum);
    let mut buckets =
        AllFloatBucketIterator::new_with(histogram, false, work).map_err(EvaluationError::from)?;
    let mut any = false;
    while buckets.advance_with(work).map_err(EvaluationError::from)? {
        let bucket = buckets.at();
        if bucket.count == 0.0 {
            continue;
        }
        text.extend_from_slice(if any { b"," } else { b",\"buckets\":[" });
        any = true;
        let boundaries = match (bucket.lower_inclusive, bucket.upper_inclusive) {
            (false, true) => b'0',
            (true, false) => b'1',
            (false, false) => b'2',
            (true, true) => b'3',
        };
        text.extend_from_slice(&[b'[', boundaries, b',']);
        json::quoted_float(&mut text, bucket.lower);
        text.push(b',');
        json::quoted_float(&mut text, bucket.upper);
        text.push(b',');
        json::quoted_float(&mut text, bucket.count);
        text.push(b']');
    }
    text.extend_from_slice(if any { b"]}]" } else { b"}]" });
    Ok(text.into())
}

/// `stats`, without the end of its object.
fn statistics(text: &mut Vec<u8>, observations: &QueryObservations, sorting: Duration) {
    let times = &observations.statistics.timings;
    text.extend_from_slice(b",\"stats\":{\"timings\":{");
    // Prometheus's two totals contain the sort of the result; the engine's end before it.
    for (index, (name, value)) in [
        ("evalTotalTime", times.eval_total_time + sorting),
        ("resultSortTime", sorting),
        ("queryPreparationTime", times.query_preparation_time),
        ("innerEvalTime", times.inner_eval_time),
        ("execQueueTime", times.exec_queue_time),
        ("execTotalTime", times.exec_total_time + sorting),
    ]
    .into_iter()
    .enumerate()
    {
        let _ = write!(text, "{}\"{name}\":", if index == 0 { "" } else { "," });
        json::float(text, value.as_secs_f64());
    }
    let samples = &observations.statistics.samples;
    let _ = write!(
        text,
        "}},\"samples\":{{\"totalQueryableSamples\":{},\"peakSamples\":{}}}",
        samples.total_queryable_samples, samples.peak_samples
    );
}

/// `netdata` in `stats`: what the query used, for `stats=all`.
pub(super) fn resources(
    text: &mut Vec<u8>,
    observations: &QueryObservations,
    usage: &Usage,
    moment: &str,
) {
    let _ = write!(
        text,
        ",\"netdata\":{{\"snapshot\":\"{moment}\",\"samplesRead\":{},\"providerCalls\":{},\"samplesFetched\":{},\"work\":{},\"outputSamples\":{},\"counterOverflowed\":{}",
        observations.statistics.samples.samples_read,
        observations.provider_calls,
        observations.samples_fetched,
        observations.work,
        observations.output_samples,
        u8::from(observations.counter_overflowed),
    );
    for (index, (pages, points)) in usage.pages.iter().zip(usage.points).enumerate() {
        let before = if index == 0 {
            ",\"storage\":{\"tiers\":["
        } else {
            ","
        };
        let _ = write!(
            text,
            "{before}{{\"pageEncounters\":{pages},\"points\":{points}}}"
        );
    }
    let _ = write!(
        text,
        "],\"reconstructionPoints\":{},\"counterOverflowed\":{}}}",
        usage.reconstruction_points,
        u8::from(usage.overflowed)
    );
    let selection = &usage.selection;
    for (index, (name, value)) in [
        ("contextsVisited", selection.contexts_visited),
        ("contextsAdmitted", selection.contexts_admitted),
        ("candidateContexts", selection.contexts_selected),
        ("instancesVisited", selection.instances_visited),
        ("candidateInstances", selection.instances_selected),
        ("metricsVisited", selection.metrics_visited),
        ("candidateMetrics", selection.metrics_selected),
        ("aliasesEmitted", selection.aliases_emitted),
        ("mainCacheReferences", selection.cache_lookups),
        ("acquiredPages", selection.acquired_pages),
        ("pinnedReplayPoints", selection.replay_points),
        ("codecPrefixPoints", selection.codec_prefix),
        ("counterPrefixPoints", selection.counter_prefix),
        ("cursorsOpened", selection.cursors_opened),
        ("readersOpened", selection.readers_opened),
    ]
    .into_iter()
    .enumerate()
    {
        let before = if index == 0 { ",\"selection\":{" } else { "," };
        let _ = write!(text, "{before}\"{name}\":{value}");
    }
    text.extend_from_slice(b"}}");
}
