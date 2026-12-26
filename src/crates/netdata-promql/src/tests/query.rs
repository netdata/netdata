// SPDX-License-Identifier: GPL-3.0-or-later
//! Queries over the samples of a fake Agent.
use super::request::{TestRequest, request, text};
use crate::agent::{Reading, labels::NAME, series, store::Query};
use netdata_agent::fake::{Fake, FakeInstance, FakeMetric};
use netdata_promql_engine::{
    ParserOptions, Selector,
    storage::{
        LabelRef, Provider, QueryProvider, Series, SeriesSelection, StorageError, TimeBounds,
    },
};

pub(super) trait StoredMetric {
    /// Adds a metric that has a sample at each second from 1 to 20, whose value is the second.
    fn stored_metric(&self, id: &str) -> FakeMetric;
}

impl StoredMetric for FakeInstance {
    fn stored_metric(&self, id: &str) -> FakeMetric {
        let sample = |second| (second, Some(second as f64));
        self.metric(id)
            .set_samples(&(1..=20).map(sample).collect::<Vec<_>>())
    }
}

pub(super) type Found<'a> = series::Series<'a>;

pub(super) const ALL_TIME: TimeBounds = TimeBounds {
    start_ms: 0,
    end_ms: i64::MAX,
};

/// Counts the selection.
pub(super) const COUNTING: Reading = Reading {
    tier: None,
    plans_tiers: false,
    absolute: false,
    names_only: false,
    may_repeat: false,
    count_selection: true,
};

pub(super) fn selector(text: &str) -> Selector {
    Selector::new(text, ParserOptions::default()).unwrap()
}

/// All labels of a series, as in PromQL. It checks that they are sorted.
pub(super) fn all_labels(series: &Found<'_>) -> String {
    let labels: Vec<_> = (0..series.label_count())
        .map(|at| series.label(at))
        .collect();
    assert!(labels.is_sorted_by(|a, b| a.name < b.name), "{labels:?}");
    let show = |label: &LabelRef<'_>| format!("{}={}", text(label.name), text(label.value));
    labels.iter().map(show).collect::<Vec<_>>().join(",")
}

/// The value of one label, empty when there is none.
pub(super) fn label(series: &Found<'_>, name: &[u8]) -> String {
    let labels = (0..series.label_count()).map(|at| series.label(at));
    let label = labels.into_iter().find(|label| label.name == name);
    label.map_or(String::new(), |label| text(label.value).into())
}

/// A series in short: metric name, chart and dimension.
pub(super) fn short(series: &Found<'_>) -> String {
    [NAME, b"netdata_chart_id", b"netdata_dimension_id"]
        .map(|name| label(series, name))
        .join("/")
}

impl TestRequest<'_> {
    /// Runs `work` in a query over this time.
    pub(super) fn query<R>(
        &self,
        reading: Reading,
        bounds: TimeBounds,
        work: impl FnOnce(&Query<'_>) -> R,
    ) -> R {
        let (provider, control) = (self.store.provider(reading), self.control());
        work(&provider.open(bounds, &control).unwrap())
    }

    /// Looks for series one after the other: each is closed before the next one is searched.
    pub(super) fn find(
        &self,
        reading: Reading,
        text: &str,
        show: impl Fn(&Found<'_>) -> String,
    ) -> Result<Vec<String>, StorageError> {
        self.query(reading, ALL_TIME, |query| {
            let selector = selector(text);
            let mut selection = query.select(selector.request(ALL_TIME), &self.control())?;
            let mut found = Vec::new();
            while let Some(series) = selection.next(&self.control())? {
                found.push(show(&series));
            }
            Ok(found)
        })
    }
}

/// What a selector finds in all hosts, in short.
pub(super) fn found(fake: &Fake, selector: &str) -> String {
    let series = request(fake, "", |request| request.find(COUNTING, selector, short));
    series.unwrap().join(" ")
}
