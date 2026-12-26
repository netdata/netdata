// SPDX-License-Identifier: GPL-3.0-or-later
//! The labels of a series: what its chart, its host and its dimension give to it, and in which order.
use netdata_agent::{
    Context, Host, Instance, InstanceInfo, Instances, Label, Labels, Text, prometheus_name,
};
use netdata_promql_engine::storage::LabelRef;
use std::{cell::OnceCell, rc::Rc};

pub(crate) const NAME: &[u8] = b"__name__";
pub(super) const CONTEXT: &[u8] = b"netdata_context";
pub(super) const HOST_ID: &[u8] = b"netdata_host_id";
pub(super) const HOST_NAME: &[u8] = b"netdata_host_name";
/// Before the name of each label of a host.
pub(super) const HOST_LABEL: &[u8] = b"netdata_host_label_";
pub(super) const CHART_ID: &[u8] = b"netdata_chart_id";
pub(super) const CHART_NAME: &[u8] = b"netdata_chart_name";
pub(super) const UNITS: &[u8] = b"netdata_units";
/// Before the name of a label of a chart that is reserved here.
const CHART_LABEL: &[u8] = b"netdata_chart_label_";
pub(super) const DIMENSION_ID: &[u8] = b"netdata_dimension_id";
pub(super) const DIMENSION_NAME: &[u8] = b"netdata_dimension_name";

fn is_reserved(name: &[u8]) -> bool {
    name.starts_with(b"netdata_") || name == NAME
}

/// The label of a chart that a series has under `name`. None when no chart can give a label with this name.
pub(super) fn chart_label(name: &[u8]) -> Option<&[u8]> {
    if !is_reserved(name) {
        return Some(name);
    }
    name.strip_prefix(CHART_LABEL)
        .filter(|label| is_reserved(label))
}

/// The value of a label, empty when there is none.
fn value<'a>(labels: &'a [Label], name: &[u8]) -> &'a [u8] {
    let label = labels.iter().find(|label| label.name.as_bytes() == name);
    label.map_or(&[], |label| label.value.as_bytes())
}

/// The two names of the series of a context.
pub(super) struct Names {
    context: Context,
    alias: OnceCell<Option<Vec<u8>>>,
}

impl Names {
    pub(super) fn new(context: Context) -> Self {
        Self {
            context,
            alias: OnceCell::new(),
        }
    }

    /// The id of the context, such as `system.cpu`.
    pub(super) fn exact(&self) -> &[u8] {
        self.context.id()
    }

    pub(super) fn instances(&self) -> Instances {
        self.context.instances()
    }

    /// The name that Prometheus accepts, such as `system_cpu`, when it is another one. It can be empty.
    pub(super) fn alias(&self) -> Option<&[u8]> {
        let alias = || Some(prometheus_name(self.exact())).filter(|name| name != self.exact());
        self.alias.get_or_init(alias).as_deref()
    }
}

/// False when `alias` cannot be the alias of `exact`. An alias has the letters and digits of the exact name in the same
/// order, and to compare them costs much less than to make it.
pub(super) fn can_be_alias(alias: &[u8], exact: &[u8]) -> bool {
    let kept = |byte: &&u8| byte.is_ascii_alphanumeric();
    alias.iter().filter(kept).eq(exact.iter().filter(kept))
}

/// What a matcher can ask of a host, besides its GUID.
pub(super) enum HostField {
    Name,
    Label(Vec<u8>),
}

/// The name and the labels of a host at one moment.
pub(super) struct HostLabels {
    name: Text,
    labels: Labels,
    /// The names of the labels in a series, in the order of `labels`.
    names: Vec<Vec<u8>>,
}

impl HostLabels {
    pub(super) fn read(host: &Host) -> Self {
        let labels = host.labels();
        let name = |label: &Label| [HOST_LABEL, label.name.as_bytes()].concat();
        Self {
            name: host.name(),
            names: labels.iter().map(name).collect(),
            labels,
        }
    }

    pub(super) fn value(&self, field: &HostField) -> &[u8] {
        match field {
            HostField::Name => self.name.as_bytes(),
            HostField::Label(name) => value(&self.labels, name),
        }
    }
}

/// What a matcher can ask of a chart, besides its id.
pub(super) enum ChartField {
    Name,
    Units,
    Label(Vec<u8>),
}

/// The texts and the labels of a chart, all of one moment.
pub(super) struct ChartTexts {
    pub(super) info: InstanceInfo,
    pub(super) labels: Labels,
}

impl ChartTexts {
    pub(super) fn value(&self, field: &ChartField) -> &[u8] {
        match field {
            ChartField::Name => self.info.name.as_bytes(),
            ChartField::Units => self.info.units.as_bytes(),
            ChartField::Label(name) => value(&self.labels, name),
        }
    }
}

/// Where a label of a series comes from.
#[derive(Clone, Copy)]
enum Place {
    Name,
    Context,
    HostId,
    HostName,
    HostLabel(usize),
    ChartId,
    ChartName,
    Units,
    ChartLabel(usize),
    /// A place in `ChartLabels::reserved`.
    ReservedLabel(usize),
    DimensionId,
    DimensionName,
}

/// The labels of all series of a chart. The names are the same for each, and so is their order, so a series needs no
/// memory for its labels.
pub(super) struct ChartLabels {
    instance: Instance,
    texts: ChartTexts,
    host: Rc<HostLabels>,
    /// The names in a series of the labels that have a reserved name, with their places in `texts`.
    reserved: Vec<(Vec<u8>, usize)>,
    /// Sorted by the bytes of the names.
    order: Vec<Place>,
}

impl ChartLabels {
    pub(super) fn new(instance: Instance, texts: ChartTexts, host: Rc<HostLabels>) -> Self {
        let own = texts.labels.iter().map(|label| label.name.as_bytes());
        let (mut reserved, mut names) = (Vec::new(), Vec::new());
        for (at, name) in own.enumerate() {
            if is_reserved(name) {
                reserved.push(([CHART_LABEL, name].concat(), at));
            } else {
                names.push((name, Place::ChartLabel(at)));
            }
        }
        for (at, (name, _)) in reserved.iter().enumerate() {
            names.push((name, Place::ReservedLabel(at)));
        }
        for (at, name) in host.names.iter().enumerate() {
            names.push((name, Place::HostLabel(at)));
        }
        names.extend([
            (NAME, Place::Name),
            (CONTEXT, Place::Context),
            (HOST_ID, Place::HostId),
            (HOST_NAME, Place::HostName),
            (CHART_ID, Place::ChartId),
            (CHART_NAME, Place::ChartName),
            (UNITS, Place::Units),
            (DIMENSION_ID, Place::DimensionId),
            (DIMENSION_NAME, Place::DimensionName),
        ]);
        names.sort_unstable_by_key(|(name, _)| *name);
        let order = names.iter().map(|(_, place)| *place).collect();
        Self {
            instance,
            texts,
            host,
            reserved,
            order,
        }
    }

    pub(super) fn instance(&self) -> &Instance {
        &self.instance
    }

    pub(super) fn texts(&self) -> &ChartTexts {
        &self.texts
    }

    pub(super) fn count(&self) -> usize {
        self.order.len()
    }

    /// A label of the series that has this metric name and this dimension.
    pub(super) fn get<'a>(
        &'a self,
        index: usize,
        name: &'a [u8],
        dimension: (&'a [u8], &'a [u8]),
    ) -> LabelRef<'a> {
        let context = self.instance.context();
        let (name, value) = match self.order[index] {
            Place::Name => (NAME, name),
            Place::Context => (CONTEXT, context.id()),
            Place::HostId => (HOST_ID, context.host().guid()),
            Place::HostName => (HOST_NAME, self.host.name.as_bytes()),
            Place::HostLabel(at) => (
                self.host.names[at].as_slice(),
                self.host.labels[at].value.as_bytes(),
            ),
            Place::ChartId => (CHART_ID, self.instance.id()),
            Place::ChartName => (CHART_NAME, self.texts.info.name.as_bytes()),
            Place::Units => (UNITS, self.texts.info.units.as_bytes()),
            Place::ChartLabel(at) => {
                let label = &self.texts.labels[at];
                (label.name.as_bytes(), label.value.as_bytes())
            }
            Place::ReservedLabel(at) => {
                let (name, at) = &self.reserved[at];
                (name.as_slice(), self.texts.labels[*at].value.as_bytes())
            }
            Place::DimensionId => (DIMENSION_ID, dimension.0),
            Place::DimensionName => (DIMENSION_NAME, dimension.1),
        };
        LabelRef { name, value }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::tests::random::Random;
    use netdata_agent::fake::Fake;

    #[test]
    fn an_alias_is_never_ruled_out() {
        const BYTES: &[u8] = b"aZ09__.:- \t\x01\x80\xc3\xff";
        let _fake = Fake::start();
        let mut random = Random::new(1);
        for _ in 0..20_000 {
            let len = random.below(8);
            let exact: Vec<_> = (0..len).map(|_| random.pick(BYTES)).collect();
            let alias = prometheus_name(&exact);
            assert!(can_be_alias(&alias, &exact), "{}", exact.escape_ascii());
        }
        assert!(can_be_alias(b"a_b", b"a.b"));
        assert!(!can_be_alias(b"a_b", b"a.c"));
        assert!(!can_be_alias(b"a_b", b"a.bc"));
        assert!(!can_be_alias(b"a_bc", b"a.b"));
    }
}
