// SPDX-License-Identifier: GPL-3.0-or-later
//! The answer of `query` and `query_range`.
use super::{
    Failure, Usage,
    json::{self, LabelKey, Notes, Writer, no_memory},
};
use crate::{
    Answer, AnswerFormat, AnswerSeries, Histogram, Point, QueryObservations, Value,
    storage::{Control, LabelsRef},
};
use go_regex::quote::quoted;
use std::io::Write;

/// The points of a series wait until the evaluation ends, so the engine keeps them as small as possible: the labels as a
/// key, and a histogram as its JSON.
pub(super) struct Json;

impl AnswerFormat for Json {
    type Labels = Box<[u8]>;
    type Histogram = Box<[u8]>;

    fn labels(&self, labels: LabelsRef<'_>) -> Box<[u8]> {
        LabelKey::encode(labels)
    }

    /// `[time,{"count":…,"sum":…,"buckets":[[boundaries,lower,upper,count],…]}]`.
    fn histogram(&self, time_ms: i64, histogram: Histogram) -> Box<[u8]> {
        let mut text = Vec::new();
        text.push(b'[');
        json::time(&mut text, time_ms);
        text.extend_from_slice(b",{\"count\":");
        json::quoted_float(&mut text, histogram.count);
        text.extend_from_slice(b",\"sum\":");
        json::quoted_float(&mut text, histogram.sum);
        for (index, bucket) in histogram.buckets.iter().enumerate() {
            text.extend_from_slice(if index == 0 { b",\"buckets\":[" } else { b"," });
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
        text.extend_from_slice(if histogram.buckets.is_empty() {
            b"}]"
        } else {
            b"]}]"
        });
        text.into()
    }
}

/// `limit` is 0 for none, and `stats` is the parameter.
pub(super) fn write(
    writer: &mut Writer,
    answer: Answer<Box<[u8]>, Box<[u8]>>,
    limit: usize,
    stats: &[u8],
    observations: &QueryObservations,
    usage: &dyn Fn() -> Usage,
    control: &Control,
) -> Result<(), Failure> {
    let mut notes = Notes {
        infos: answer.infos,
        warnings: answer.warnings,
    };
    let name = match &answer.value {
        Value::Scalar(_) => "scalar",
        Value::String(_) => "string",
        Value::Vector(_) => "vector",
        Value::Matrix(_) => "matrix",
    };
    let _ = write!(
        writer.text,
        "{{\"status\":\"success\",\"data\":{{\"resultType\":\"{name}\",\"result\":["
    );
    let matrix = matches!(answer.value, Value::Matrix(_));
    match answer.value {
        Value::Scalar(point) => {
            json::scalar_time(&mut writer.text, point.time_ms);
            writer.text.push(b',');
            json::scalar(&mut writer.text, point.value);
        }
        Value::String(point) => {
            writer.room(point.value.len())?;
            json::scalar_time(&mut writer.text, point.time_ms);
            writer.text.push(b',');
            json::string_result(&mut writer.text, &point.value);
        }
        Value::Vector(mut all) | Value::Matrix(mut all) => {
            if limit != 0 && limit < all.len() {
                all.truncate(limit);
                notes.truncated();
            }
            for (index, series) in all.into_iter().enumerate() {
                if index != 0 {
                    writer.text.push(b',');
                }
                write_series(writer, series, matrix, control)?;
            }
        }
    }
    writer.text.push(b']');

    // How long the end becomes is only known afterwards.
    let mut end = Vec::new();
    let text = &mut end;
    if !matches!(stats, b"" | b"true" | b"all") {
        let warning = format!(
            "value {} for parameter \"stats\" is deprecated and will be rejected in the next major release, use \"true\" or \"all\"",
            quoted(stats)
        );
        notes.warnings.push(warning.into_bytes());
    }
    if !stats.is_empty() {
        statistics(text, observations);
        if stats == b"all" {
            resources(
                text,
                observations,
                &usage(),
                "evaluation-before-output-commit",
            );
        }
        text.push(b'}');
    }
    text.push(b'}');
    notes.write(text);
    text.push(b'}');
    writer.text.try_reserve(end.len()).map_err(no_memory)?;
    writer.text.append(&mut end);
    control.check()?;
    Ok(())
}

fn write_series(
    writer: &mut Writer,
    series: AnswerSeries<Box<[u8]>, Box<[u8]>>,
    matrix: bool,
    control: &Control,
) -> Result<(), Failure> {
    writer.room(series.labels.len())?;
    writer.text.extend_from_slice(b"{\"metric\":");
    LabelKey::write(&series.labels, &mut writer.text);
    let float = |text: &mut Vec<u8>, point: &Point<f64>| {
        text.push(b'[');
        json::time(text, point.time_ms);
        text.push(b',');
        json::quoted_float(text, point.value);
        text.push(b']');
    };
    let histogram =
        |text: &mut Vec<u8>, point: &Point<Box<[u8]>>| text.extend_from_slice(&point.value);
    write_points(writer, "value", series.floats, matrix, control, float)?;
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
) -> Result<(), Failure> {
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

/// `stats`, without the end of its object.
fn statistics(text: &mut Vec<u8>, observations: &QueryObservations) {
    let times = &observations.statistics.timings;
    text.extend_from_slice(b",\"stats\":{\"timings\":{");
    for (index, (name, value)) in [
        ("evalTotalTime", times.eval_total_time),
        ("resultSortTime", times.result_sort_time),
        ("queryPreparationTime", times.query_preparation_time),
        ("innerEvalTime", times.inner_eval_time),
        ("execQueueTime", times.exec_queue_time),
        ("execTotalTime", times.exec_total_time),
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
    // The engine does not count what a data source does: here one for each sample, and the search.
    let work = observations
        .work
        .saturating_add(observations.samples_fetched)
        .saturating_add(usage.work);
    let _ = write!(
        text,
        ",\"netdata\":{{\"snapshot\":\"{moment}\",\"samplesRead\":{},\"providerCalls\":{},\"samplesFetched\":{},\"work\":{},\"outputSamples\":{},\"counterOverflowed\":{}",
        observations.statistics.samples.samples_read,
        observations.provider_calls,
        observations.samples_fetched,
        work,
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
