// SPDX-License-Identifier: GPL-3.0-or-later
//! The matchers of a selector, sorted by the level of the walk that knows the value of their label. The name of a label
//! belongs to one level, so a series that passed all levels matches the selector.
use super::{
    labels::{self, ChartField, HostField, can_be_alias},
    usage::Counters,
};
use netdata_agent::Text;
use netdata_promql_engine::storage::{MatchType, Matcher, SelectionRequest};

pub(super) struct Matching<'a> {
    /// Where the compared bytes count, when the request wants to know them.
    usage: Option<&'a Counters>,
    /// A matcher needs a value for a label that no series has.
    impossible: bool,
    host_id: Vec<Matcher>,
    host: Vec<(HostField, Matcher)>,
    context: Vec<Matcher>,
    name: Vec<Matcher>,
    chart_id: Vec<Matcher>,
    chart: Vec<(ChartField, Matcher)>,
    dimension_id: Vec<Matcher>,
    dimension_name: Vec<Matcher>,
}

impl<'a> Matching<'a> {
    pub(super) fn new(request: SelectionRequest<'_>, usage: Option<&'a Counters>) -> Self {
        let mut matching = Self {
            usage,
            impossible: false,
            host_id: Vec::new(),
            host: Vec::new(),
            context: Vec::new(),
            name: Vec::new(),
            chart_id: Vec::new(),
            chart: Vec::new(),
            dimension_id: Vec::new(),
            dimension_name: Vec::new(),
        };
        for matcher in request.matchers() {
            matching.count(matcher.name().len() + matcher.value().len());
            matching.add(matcher.clone());
        }
        matching
    }

    fn count(&self, bytes: usize) {
        if let Some(usage) = self.usage {
            usage.add(bytes as u64, |usage| &mut usage.work);
        }
    }

    /// Whether the value matches. Counts the bytes that this looks at.
    fn matches(&self, matcher: &Matcher, value: &[u8]) -> bool {
        self.count(match matcher.kind() {
            MatchType::Equal | MatchType::NotEqual if matcher.value().len() != value.len() => 0,
            _ => value.len(),
        });
        matcher.matches(value)
    }

    fn add(&mut self, matcher: Matcher) {
        match matcher.name() {
            labels::NAME => self.name.push(matcher),
            labels::CONTEXT => self.context.push(matcher),
            labels::HOST_ID => self.host_id.push(matcher),
            labels::HOST_NAME => self.host.push((HostField::Name, matcher)),
            labels::CHART_ID => self.chart_id.push(matcher),
            labels::CHART_NAME => self.chart.push((ChartField::Name, matcher)),
            labels::UNITS => self.chart.push((ChartField::Units, matcher)),
            labels::DIMENSION_ID => self.dimension_id.push(matcher),
            labels::DIMENSION_NAME => self.dimension_name.push(matcher),
            name => {
                if let Some(label) = name.strip_prefix(labels::HOST_LABEL) {
                    self.host.push((HostField::Label(label.into()), matcher));
                } else if let Some(label) = labels::chart_label(name) {
                    self.chart.push((ChartField::Label(label.into()), matcher));
                } else {
                    self.impossible |= !self.matches(&matcher, b"");
                }
            }
        }
    }

    fn all(&self, matchers: &[Matcher], value: &[u8]) -> bool {
        matchers.iter().all(|matcher| self.matches(matcher, value))
    }

    fn all_fields<'v, F>(&self, matchers: &[(F, Matcher)], value: impl Fn(&F) -> &'v [u8]) -> bool {
        let matches = |(field, matcher): &(F, Matcher)| self.matches(matcher, value(field));
        matchers.iter().all(matches)
    }

    /// The only context that can match, when a matcher names it. `a_b` as a metric name can mean `a_b` and `a.b`, and
    /// only an exact name can have a dot.
    pub(super) fn only_context(&self) -> Option<&[u8]> {
        let equal = |matcher: &&Matcher| matcher.kind() == MatchType::Equal;
        let exact = |matcher: &&Matcher| equal(matcher) && matcher.value().contains(&b'.');
        let context = self.context.iter().find(equal);
        let matcher = context.or_else(|| self.name.iter().find(exact))?;
        Some(matcher.value())
    }

    /// `value` is asked only when the GUID matches.
    pub(super) fn host<'v>(&self, id: &[u8], value: impl Fn(&HostField) -> &'v [u8]) -> bool {
        !self.impossible && self.all(&self.host_id, id) && self.all_fields(&self.host, value)
    }

    pub(super) fn context(&self, id: &[u8]) -> bool {
        self.all(&self.context, id)
    }

    /// Whether the series of a context match under this one of its two names.
    pub(super) fn name(&self, name: &[u8]) -> bool {
        self.all(&self.name, name)
    }

    /// False when the series of the context with this id cannot match under their alias.
    pub(super) fn can_accept_alias(&self, exact: &[u8]) -> bool {
        let mut names = self.name.iter();
        names.all(|name| name.kind() != MatchType::Equal || can_be_alias(name.value(), exact))
    }

    pub(super) fn chart_id(&self, id: &[u8]) -> bool {
        self.all(&self.chart_id, id)
    }

    /// Everything of the chart except its id.
    pub(super) fn chart<'v>(&self, value: impl Fn(&ChartField) -> &'v [u8]) -> bool {
        self.all_fields(&self.chart, value)
    }

    /// Whether the labels of the chart match, each asked alone. Everything else of the chart is not looked at.
    pub(super) fn chart_labels<E>(
        &self,
        value: impl Fn(&[u8]) -> Result<Text, E>,
    ) -> Result<bool, E> {
        for (field, matcher) in &self.chart {
            if let ChartField::Label(name) = field
                && !self.matches(matcher, value(name)?.as_bytes())
            {
                return Ok(false);
            }
        }
        Ok(true)
    }

    pub(super) fn dimension_id(&self, id: &[u8]) -> bool {
        self.all(&self.dimension_id, id)
    }

    pub(super) fn dimension_name(&self, name: &[u8]) -> bool {
        self.all(&self.dimension_name, name)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::tests::random::Random;
    use go_regex::quote::quoted;
    use netdata_promql_engine::{
        ParserOptions, Selector,
        storage::{LabelRef, TimeBounds},
    };
    use std::io::Write;

    const KINDS: [&str; 4] = ["=", "!=", "=~", "!~"];
    const ALL_TIME: TimeBounds = TimeBounds {
        start_ms: 0,
        end_ms: i64::MAX,
    };

    /// Names that a label of the Agent can have, with the ones that this module gives a meaning.
    const KEYS: [&[u8]; 14] = [
        b"a",
        b"a.b",
        b"\xff\x80",
        b"netdata",
        b"netdata_",
        b"netdata_x",
        b"netdata_context",
        b"netdata_host_id",
        b"netdata_host_label_a",
        b"netdata_chart_label_a",
        b"netdata_chart_label_netdata_x",
        b"netdata_host_label_",
        b"netdata_chart_label_",
        b"__name__",
    ];

    /// Few values, so that they are often equal. A regex reads each of them as a pattern that matches itself or more.
    const VALUES: [&[u8]; 7] = [b"", b"a", b"b", b"a.b", b"a_b", b"\xff\x80", b"netdata_x"];
    const PATTERNS: [&[u8]; 7] = [b"", b"a", b".*", b".+", b"a.b|b", b"a?", b"(?s).."];

    fn labels(random: &mut Random) -> Vec<(&'static [u8], &'static [u8])> {
        let own = KEYS.into_iter().filter(|_| random.below(3) == 0);
        let own: Vec<_> = own.collect();
        own.into_iter()
            .map(|key| (key, random.pick(&VALUES)))
            .collect()
    }

    fn value<'a>(labels: &[(&[u8], &'a [u8])], name: &[u8]) -> &'a [u8] {
        let label = labels.iter().find(|(key, _)| *key == name);
        label.map_or(b"", |(_, value)| value)
    }

    /// A selector of matchers, each a name, an operator and a value.
    fn selector(matchers: &[(&[u8], &str, &[u8])]) -> Selector {
        let mut text = Vec::new();
        for (name, operator, value) in matchers {
            let comma = if text.is_empty() { "" } else { "," };
            write!(text, "{comma}{}{operator}{}", quoted(name), quoted(value)).unwrap();
        }
        let text = [b"{", &text[..], b"}"].concat();
        Selector::new(text, ParserOptions::default()).unwrap()
    }

    /// The levels of the walk, one after the other, give the answer that the engine gets from all labels of the series.
    #[test]
    fn the_levels_agree_with_a_check_of_all_labels() {
        const FIXED: [&[u8]; 9] = [
            labels::NAME,
            labels::CONTEXT,
            labels::HOST_ID,
            labels::HOST_NAME,
            labels::CHART_ID,
            labels::CHART_NAME,
            labels::UNITS,
            labels::DIMENSION_ID,
            labels::DIMENSION_NAME,
        ];
        let mut names: Vec<Vec<u8>> = FIXED
            .iter()
            .chain(&KEYS)
            .map(|name| name.to_vec())
            .collect();
        for key in KEYS {
            names.push([labels::HOST_LABEL, key].concat());
            names.push([b"netdata_chart_label_", key].concat());
        }
        // The parser refuses the others.
        names.retain(|name| std::str::from_utf8(name).is_ok());
        let mut random = Random::new(1);
        let mut found = [0, 0];
        for round in 0..200_000 {
            let fixed = FIXED.map(|_| random.pick(&VALUES));
            let (host, chart) = (labels(&mut random), labels(&mut random));
            let count = random.below(4);
            let mut matcher = || {
                let kind = random.pick(&KINDS);
                let value = random.pick(if kind.contains('~') {
                    &PATTERNS
                } else {
                    &VALUES
                });
                (&*names[random.below(names.len())], kind, value)
            };
            let matchers: Vec<_> = (0..count).map(|_| matcher()).collect();
            let selector = selector(&matchers);

            let host_name = |key: &[u8]| [labels::HOST_LABEL, key].concat();
            let chart_name = |key: &[u8]| match key {
                b"__name__" => b"netdata_chart_label___name__".to_vec(),
                key if key.starts_with(b"netdata_") => [b"netdata_chart_label_", key].concat(),
                key => key.to_vec(),
            };
            let mut all: Vec<(Vec<u8>, &[u8])> = Vec::new();
            all.extend(
                FIXED
                    .iter()
                    .zip(fixed)
                    .map(|(name, value)| (name.to_vec(), value)),
            );
            all.extend(host.iter().map(|(key, value)| (host_name(key), *value)));
            all.extend(chart.iter().map(|(key, value)| (chart_name(key), *value)));
            all.sort();
            let views: Vec<_> = all
                .iter()
                .map(|(name, value)| LabelRef { name, value })
                .collect();
            let expected = selector.matches(&views);

            let matching = Matching::new(selector.request(ALL_TIME), None);
            let [
                name,
                context,
                host_id,
                hostname,
                chart_id,
                chart_name,
                units,
                id,
                dimension,
            ] = fixed;
            let actual = matching.host(host_id, |field| match field {
                HostField::Name => hostname,
                HostField::Label(name) => value(&host, name),
            }) && matching.only_context().is_none_or(|only| {
                // A metric name with a dot names the context of the series.
                only == context || only == name
            }) && matching.context(context)
                && matching.name(name)
                && matching.chart_id(chart_id)
                && matching.chart(|field| match field {
                    ChartField::Name => chart_name,
                    ChartField::Units => units,
                    ChartField::Label(name) => value(&chart, name),
                })
                && matching.dimension_id(id)
                && matching.dimension_name(dimension);
            assert_eq!(actual, expected, "round {round}: {matchers:?} on {all:?}");
            if count > 1 {
                found[usize::from(actual)] += 1;
            }
        }
        // Both answers come often enough to say something.
        assert!(found.iter().all(|count| *count > 10_000), "{found:?}");
    }

    #[test]
    fn only_an_exact_name_leads_to_one_context() {
        let only = |name, operator, value| {
            let selector = selector(&[(name, operator, value)]);
            let matching = Matching::new(selector.request(ALL_TIME), None);
            matching.only_context().map(<[u8]>::to_vec)
        };
        let (name, context) = (labels::NAME, labels::CONTEXT);
        assert_eq!(only(context, "=", b"a"), Some(b"a".into()));
        assert_eq!(only(name, "=", b"a.b"), Some(b"a.b".into()));
        assert_eq!(only(name, "=", b"a_b"), None);
        assert_eq!(only(name, "!=", b"a.b"), None);
        assert_eq!(only(context, "!=", b"a"), None);
        assert_eq!(only(b"x", "=", b"a.b"), None);
    }
}
