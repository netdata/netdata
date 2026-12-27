// SPDX-License-Identifier: GPL-3.0-or-later
//! The Agent's data for one request, as the storage of the engine.
use super::{
    describe::describe,
    errors,
    matching::Matching,
    selection::{Known, Selection},
    series::has_seconds,
    usage::{Counters, SelectionUsage, Usage},
};
use netdata_agent::{Agent, ReadGroup, Stop};
use netdata_promql_engine::storage::{
    self, Control, SelectionRequest, StorageError, TierPlan, TimeBounds,
};
use std::{cell::Cell, rc::Rc};

/// What an endpoint reads, besides its time range.
#[derive(Clone, Copy, Default)]
pub(crate) struct Reading {
    pub(crate) tier: Option<u32>,
    /// The evaluator may choose how coarse the samples are.
    pub(crate) plans_tiers: bool,
    pub(crate) absolute: bool,
    pub(crate) names_only: bool,
    /// Only label names and values are wanted, so a series may come twice.
    pub(crate) may_repeat: bool,
    pub(crate) count_selection: bool,
}

/// The type, help text and unit of a metric.
#[derive(Clone, Copy)]
pub(crate) struct Description<'a> {
    pub(crate) name: &'a [u8],
    pub(crate) kind: &'a [u8],
    pub(crate) help: &'a [u8],
    pub(crate) unit: &'a [u8],
}

/// The Agent's data for one request.
pub(crate) struct Store<'a> {
    pub(crate) agent: Agent,
    /// The GUID of the only host to read, empty for all hosts.
    pub(crate) host: &'a [u8],
    /// Cursors keep every page in memory that can be read again.
    pub(crate) pin_window: bool,
    pub(super) usage: Counters,
}

impl<'a> Store<'a> {
    pub(crate) fn new(agent: Agent, host: &'a [u8], pin_window: bool) -> Self {
        Self {
            agent,
            host,
            pin_window,
            usage: Counters::default(),
        }
    }
}

/// The stop of a query for the crate `netdata-agent`.
fn stop(control: &Control) -> Stop<'_> {
    Stop::new(control.cancellation.flag(), control.deadline)
}

impl Store<'_> {
    pub(crate) fn provider(&self, reading: Reading) -> Provider<'_> {
        Provider {
            store: self,
            reading,
        }
    }

    pub(crate) fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError> {
        describe(self.agent, self.host, metric, &stop(control), visit)
    }

    pub(crate) fn usage(&self) -> Usage {
        self.usage.get()
    }
}

pub(crate) struct Provider<'a> {
    store: &'a Store<'a>,
    reading: Reading,
}

impl storage::Provider for Provider<'_> {
    type Query<'a>
        = Query<'a>
    where
        Self: 'a;

    fn open<'a>(
        &'a self,
        bounds: TimeBounds,
        control: &'a Control,
    ) -> Result<Query<'a>, StorageError> {
        let stop = stop(control);
        errors::check(&stop)?;
        Ok(Query {
            store: self.store,
            reading: self.reading,
            stop,
            bounds,
            has_seconds: has_seconds(bounds),
            plan: Cell::new(None),
            known: Rc::default(),
            group: ReadGroup::new(self.store.agent),
        })
    }
}

pub(crate) struct Query<'a> {
    pub(crate) store: &'a Store<'a>,
    pub(crate) reading: Reading,
    pub(crate) stop: Stop<'a>,
    pub(crate) bounds: TimeBounds,
    /// Whether a sample can be in the bounds.
    pub(crate) has_seconds: bool,
    pub(crate) plan: Cell<Option<TierPlan>>,
    pub(super) known: Rc<Known>,
    /// The cursors of the query read ahead for each other.
    pub(crate) group: ReadGroup,
}

impl Query<'_> {
    /// The usage, when the request wants to know it.
    pub(super) fn usage(&self) -> Option<&Counters> {
        self.reading.count_selection.then_some(&self.store.usage)
    }

    pub(crate) fn count(&self, figure: impl FnOnce(&mut SelectionUsage) -> &mut u64) {
        if let Some(usage) = self.usage() {
            usage.add(1, |usage| figure(&mut usage.selection));
        }
    }
}

impl storage::QueryProvider for Query<'_> {
    fn requests_tier_plan(&self) -> bool {
        self.reading.plans_tiers
    }

    fn set_tier_plan(&self, plan: TierPlan) {
        self.plan.set(Some(plan));
    }

    type Selection<'a>
        = Selection<'a>
    where
        Self: 'a;

    fn select(
        &self,
        request: SelectionRequest<'_>,
        _: &Control,
    ) -> Result<Selection<'_>, StorageError> {
        errors::check(&self.stop)?;
        let mut matchers = request.matchers();
        let names_only = self.reading.names_only
            && matchers.all(|matcher| matcher.name() == super::labels::NAME);
        let matching = Matching::new(request, self.usage());
        Ok(Selection::new(self, matching, names_only))
    }
}
