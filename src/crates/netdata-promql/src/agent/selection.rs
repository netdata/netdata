// SPDX-License-Identifier: GPL-3.0-or-later
//! The walk over hosts, contexts, charts and dimensions that finds the series of a selector, and what one query knows
//! of the hosts and charts that it found.
use super::{
    errors,
    labels::{ChartField, ChartLabels, ChartTexts, HostLabels, Names},
    matching::Matching,
    series::Series,
    store::Query,
};
use netdata_agent::{
    Agent, Context, Host, HostEntry, Hosts, Instance, InstanceKey, Instances, Metric, Metrics,
    Stop, Text, Unavailable, Uuid,
};
use netdata_promql_engine::storage::{self, Control, StorageError};
use std::{
    cell::{OnceCell, RefCell},
    collections::{HashMap, HashSet},
    rc::{Rc, Weak},
    thread,
    time::Duration,
};

/// The hosts that the living series of a query use, by GUID.
pub(super) type KnownHosts = RefCell<HashMap<Vec<u8>, Weak<HostState>>>;

/// An open host, with its name and labels as the query saw them first.
pub(super) struct HostState {
    host: Host,
    labels: OnceCell<Rc<HostLabels>>,
    known: Rc<KnownHosts>,
}

impl HostState {
    fn new(host: Host, known: &Rc<KnownHosts>) -> Rc<Self> {
        let guid = host.guid().to_vec();
        let state = Rc::new(Self {
            host,
            labels: OnceCell::new(),
            known: known.clone(),
        });
        known.borrow_mut().insert(guid, Rc::downgrade(&state));
        state
    }

    /// The contexts of the host, or only the one with this id.
    pub(super) fn contexts(&self, only: Option<&[u8]>) -> Box<dyn Iterator<Item = Context>> {
        match only {
            Some(id) => Box::new(self.host.context(id).into_iter()),
            None => Box::new(self.host.contexts()),
        }
    }

    fn labels(&self) -> &Rc<HostLabels> {
        self.labels
            .get_or_init(|| Rc::new(HostLabels::read(&self.host)))
    }
}

impl Drop for HostState {
    fn drop(&mut self) {
        self.known.borrow_mut().remove(self.host.guid());
    }
}

/// The hosts of the Agent that can be read, or the one that the request names.
pub(super) struct HostWalk<'a> {
    agent: Agent,
    /// The GUID of the only host. Taken when the walk was there.
    only: Option<&'a [u8]>,
    all: Option<Hosts>,
    known: Rc<KnownHosts>,
}

impl<'a> HostWalk<'a> {
    /// An empty `guid` stands for all hosts.
    pub(super) fn new(agent: Agent, guid: &'a [u8], known: Rc<KnownHosts>) -> Self {
        let all = guid.is_empty();
        Self {
            agent,
            only: (!all).then_some(guid),
            all: all.then(|| agent.hosts()),
            known,
        }
    }

    /// The next host. Waits for a host that is not ready, and fails for one that will not be. Skips a host that was
    /// removed.
    pub(super) fn next(&mut self, stop: &Stop<'_>) -> Result<Option<Rc<HostState>>, StorageError> {
        if let Some(guid) = self.only.take() {
            // A host that was removed can have been added again, and then a new search finds it.
            for _ in 0..2 {
                if let Some(host) = self.known(guid) {
                    return Ok(Some(host));
                }
                let Some(entry) = self.agent.host(guid) else {
                    break;
                };
                if let Some(host) = open(&entry, stop)? {
                    return Ok(Some(HostState::new(host, &self.known)));
                }
            }
            return Ok(None);
        }
        while let Some(entry) = self.all.as_mut().and_then(Iterator::next) {
            if let Some(host) = self.known(entry.guid()) {
                return Ok(Some(host));
            }
            if let Some(host) = open(&entry, stop)? {
                return Ok(Some(HostState::new(host, &self.known)));
            }
        }
        Ok(None)
    }

    fn known(&self, guid: &[u8]) -> Option<Rc<HostState>> {
        self.known.borrow().get(guid).and_then(Weak::upgrade)
    }
}

/// Opens a host as soon as it is ready. None when it was removed.
fn open(entry: &HostEntry, stop: &Stop<'_>) -> Result<Option<Host>, StorageError> {
    loop {
        errors::check(stop)?;
        match entry.open() {
            Ok(host) => return Ok(Some(host)),
            Err(Unavailable::Busy) => thread::sleep(Duration::from_millis(1)),
            Err(Unavailable::Gone) => return Ok(None),
            Err(Unavailable::LoadFailed) => return Err(errors::host_not_loaded()),
        }
    }
}

/// What the living series of a query use, so that all selectors of the query get the same labels and the same stored
/// data.
#[derive(Default)]
pub(super) struct Known {
    hosts: Rc<KnownHosts>,
    /// An entry goes with its chart. The chart holds its instance, so the key stands for no other one.
    charts: RefCell<HashMap<InstanceKey, Weak<Chart>>>,
}

/// A chart that matched a selector.
pub(super) struct Chart {
    pub(super) labels: ChartLabels,
    _host: Rc<HostState>,
    /// The dimensions whose series live, by id. An entry goes with its dimension.
    dimensions: RefCell<HashMap<Vec<u8>, Weak<Dimension>>>,
    known: Rc<Known>,
}

/// A dimension that became a series.
pub(super) struct Dimension {
    uuid: Uuid,
    pub(super) metric: Metric,
    pub(super) name: Text,
    pub(super) data: netdata_agent::Series,
    /// None when only the metric names matter.
    pub(super) chart: Option<Rc<Chart>>,
}

impl Drop for Dimension {
    fn drop(&mut self) {
        if let Some(chart) = &self.chart {
            chart.dimensions.borrow_mut().remove(self.metric.id());
        }
    }
}

impl Chart {
    fn new(
        instance: Instance,
        texts: ChartTexts,
        host: Rc<HostState>,
        known: &Rc<Known>,
    ) -> Rc<Self> {
        let key = instance.key();
        let chart = Rc::new(Self {
            labels: ChartLabels::new(instance, texts, host.labels().clone()),
            _host: host,
            dimensions: RefCell::default(),
            known: known.clone(),
        });
        known.charts.borrow_mut().insert(key, Rc::downgrade(&chart));
        chart
    }

    fn dimension(&self, id: &[u8]) -> Option<Rc<Dimension>> {
        self.dimensions.borrow().get(id).and_then(Weak::upgrade)
    }
}

impl Drop for Chart {
    fn drop(&mut self) {
        let key = self.labels.instance().key();
        self.known.charts.borrow_mut().remove(&key);
    }
}

/// The series of one selector. Each `next` goes on from the place where the last one ended.
pub(crate) struct Selection<'a> {
    query: &'a Query<'a>,
    matching: Matching<'a>,
    /// One series of each context is enough, and it needs no other labels than the names.
    names_only: bool,
    hosts: HostWalk<'a>,
    host: Option<InHost>,
    context: Option<InContext>,
    chart: Option<InChart>,
    /// The metrics of this host that became series. A chart that moves to another context during the search takes them
    /// with it, and would give them again there.
    found: HashSet<Uuid>,
    /// Whether the labels of the last chart did not match. Then the next one is asked for single labels first.
    look_first: bool,
    /// The last series, again under its second name.
    alias: Option<Series<'a>>,
}

struct InHost {
    state: Rc<HostState>,
    contexts: Box<dyn Iterator<Item = Context>>,
}

struct InContext {
    names: Rc<Names>,
    instances: Instances,
    /// Whether the matchers accept the first name.
    exact: bool,
    /// Whether there is a second name that they accept. Not known before it is needed.
    alias: OnceCell<bool>,
    selected: bool,
}

struct InChart {
    instance: Instance,
    metrics: Metrics,
    /// The chart after its labels matched.
    known: Option<Rc<Chart>>,
    selected: bool,
}

impl<'a> Selection<'a> {
    pub(super) fn new(query: &'a Query<'a>, matching: Matching<'a>, names_only: bool) -> Self {
        let store = query.store;
        Self {
            query,
            matching,
            names_only,
            hosts: HostWalk::new(store.agent, store.host, query.known.hosts.clone()),
            host: None,
            context: None,
            chart: None,
            found: HashSet::new(),
            look_first: true,
            alias: None,
        }
    }

    /// One step of the walk: every object that it looks at.
    fn step(&self) -> Result<(), StorageError> {
        if let Some(usage) = self.query.usage() {
            usage.add(1, |usage| &mut usage.work);
        }
        errors::check(&self.query.stop)
    }

    fn next_host(&mut self) -> Result<bool, StorageError> {
        let Some(state) = self.hosts.next(&self.query.stop)? else {
            return Ok(false);
        };
        self.step()?;
        if self
            .matching
            .host(state.host.guid(), |field| state.labels().value(field))
        {
            let contexts = state.contexts(self.matching.only_context());
            self.found.clear();
            self.host = Some(InHost { state, contexts });
        }
        Ok(true)
    }

    /// Goes to the next context that can have series. False at the end of the host.
    fn next_context(&mut self) -> Result<bool, StorageError> {
        while let Some(context) = self.host.as_mut().and_then(|host| host.contexts.next()) {
            self.step()?;
            self.query.count(|usage| &mut usage.contexts_visited);
            if !self.matching.context(context.id()) {
                continue;
            }
            let names = Names::new(context);
            let exact = self.matching.name(names.exact());
            let alias = OnceCell::new();
            if !exact && !*alias.get_or_init(|| self.accepts_alias(&names)) {
                continue;
            }
            self.query.count(|usage| &mut usage.contexts_admitted);
            self.context = Some(InContext {
                instances: names.instances(),
                names: Rc::new(names),
                exact,
                alias,
                selected: false,
            });
            return Ok(true);
        }
        Ok(false)
    }

    fn accepts_alias(&self, names: &Names) -> bool {
        self.matching.can_accept_alias(names.exact())
            && names.alias().is_some_and(|name| self.matching.name(name))
    }

    /// Goes to the next chart that can have series. False at the end of the context.
    fn next_chart(&mut self) -> Result<bool, StorageError> {
        while let Some(instance) = self
            .context
            .as_mut()
            .and_then(|context| context.instances.next())
        {
            self.step()?;
            self.query.count(|usage| &mut usage.instances_visited);
            if !self.matching.chart_id(instance.id()) {
                continue;
            }
            let known = self.known_chart(&instance);
            if let Some(chart) = &known
                && !self.matches_chart(chart.labels.texts())
            {
                continue;
            }
            self.chart = Some(InChart {
                metrics: instance.metrics(),
                instance,
                known,
                selected: false,
            });
            return Ok(true);
        }
        Ok(false)
    }

    fn known_chart(&self, instance: &Instance) -> Option<Rc<Chart>> {
        if self.names_only {
            return None;
        }
        let charts = self.query.known.charts.borrow();
        charts.get(&instance.key()).and_then(Weak::upgrade)
    }

    fn matches_chart(&self, texts: &ChartTexts) -> bool {
        self.matching.chart(|field: &ChartField| texts.value(field))
    }

    /// The next dimension that is a series. None at the end of the chart.
    fn next_dimension(&mut self) -> Result<Option<Rc<Dimension>>, StorageError> {
        while let Some(metric) = self.chart.as_mut().and_then(|chart| chart.metrics.next()) {
            self.step()?;
            self.query.count(|usage| &mut usage.metrics_visited);
            if !self.matching.dimension_id(metric.id()) {
                continue;
            }
            let chart = self.chart.as_ref().and_then(|chart| chart.known.as_ref());
            if let Some(dimension) = chart.and_then(|chart| chart.dimension(metric.id())) {
                if self.matching.dimension_name(dimension.name.as_bytes())
                    && self.is_new(dimension.uuid)
                {
                    return Ok(Some(dimension));
                }
                continue;
            }
            let Some(info) = metric.info() else {
                continue;
            };
            if !self.matching.dimension_name(info.name.as_bytes()) {
                continue;
            }
            // Only now, because the labels of a chart that is not collected can cost a read of the database.
            if !self.names_only && !self.read_chart()? {
                return Ok(None);
            }
            let host = metric.instance().context().host();
            let Some(data) = self.query.open(host, info.uuid, info.counter)? else {
                continue;
            };
            if !self.is_new(info.uuid) {
                continue;
            }
            let dimension = Rc::new(Dimension {
                uuid: info.uuid,
                name: info.name,
                data,
                metric,
                chart: self.chart.as_ref().and_then(|chart| chart.known.clone()),
            });
            if let Some(chart) = &dimension.chart {
                let id = dimension.metric.id().to_vec();
                let known = Rc::downgrade(&dimension);
                chart.dimensions.borrow_mut().insert(id, known);
            }
            return Ok(Some(dimension));
        }
        Ok(None)
    }

    /// Whether this search did not give the metric yet. Label names and values are right for both contexts of a chart that
    /// moved, so a search for them remembers nothing.
    fn is_new(&mut self, uuid: Uuid) -> bool {
        self.query.reading.may_repeat || self.found.insert(uuid)
    }

    /// Reads the labels of the chart, unless the query has them. False when they do not match.
    fn read_chart(&mut self) -> Result<bool, StorageError> {
        let (Some(host), Some(chart)) = (&self.host, &self.chart) else {
            return Ok(false);
        };
        if chart.known.is_some() {
            return Ok(true);
        }
        // To look at one label costs much less than to copy all, but is lost when the chart matches.
        let label = |name: &[u8]| chart.instance.label(name, &self.query.stop);
        if self.look_first && !self.matching.chart_labels(label).map_err(errors::labels)? {
            return Ok(false);
        }
        // All matchers again, because the labels can have changed.
        let (info, labels) = chart
            .instance
            .read(&self.query.stop)
            .map_err(errors::labels)?;
        let texts = ChartTexts { info, labels };
        self.look_first = !self.matches_chart(&texts);
        if self.look_first {
            return Ok(false);
        }
        let (instance, host) = (chart.instance.clone(), host.state.clone());
        let known = Chart::new(instance, texts, host, &self.query.known);
        if let Some(chart) = &mut self.chart {
            chart.known = Some(known);
        }
        Ok(true)
    }

    /// The series of a dimension, under one name or both.
    fn select(&mut self, dimension: Rc<Dimension>) -> Option<Series<'a>> {
        let query = self.query;
        let context = self.context.as_ref()?;
        let has_alias = *context
            .alias
            .get_or_init(|| self.accepts_alias(&context.names));
        let mut series = Series {
            query,
            names: context.names.clone(),
            is_alias: false,
            dimension,
        };
        if !context.exact {
            series = series.alias();
            query.count(|usage| &mut usage.aliases_emitted);
        } else if has_alias {
            self.alias = Some(series.alias());
        }
        query.count(|usage| &mut usage.metrics_selected);
        if let Some(context) = &mut self.context
            && !std::mem::replace(&mut context.selected, true)
        {
            query.count(|usage| &mut usage.contexts_selected);
        }
        if let Some(chart) = &mut self.chart
            && !std::mem::replace(&mut chart.selected, true)
        {
            query.count(|usage| &mut usage.instances_selected);
        }
        if self.names_only {
            (self.context, self.chart) = (None, None);
        }
        Some(series)
    }
}

impl<'a> storage::SeriesSelection for Selection<'a> {
    type Series = Series<'a>;

    fn next(&mut self, _: &Control) -> Result<Option<Series<'a>>, StorageError> {
        errors::check(&self.query.stop)?;
        if let Some(series) = self.alias.take() {
            self.query.count(|usage| &mut usage.aliases_emitted);
            return Ok(Some(series));
        }
        if !self.query.has_seconds {
            return Ok(None);
        }
        loop {
            if self.chart.is_some() {
                if let Some(dimension) = self.next_dimension()? {
                    return Ok(self.select(dimension));
                }
                self.chart = None;
            } else if self.context.is_some() {
                if !self.next_chart()? {
                    self.context = None;
                }
            } else if self.host.is_some() {
                if !self.next_context()? {
                    self.host = None;
                }
            } else if !self.next_host()? {
                return Ok(None);
            }
        }
    }
}
