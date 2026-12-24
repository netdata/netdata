// SPDX-License-Identifier: GPL-3.0-or-later
//! The Agent as the store of the HTTP API and as the storage of the engine.
use super::{
    describe::describe,
    matching::Matching,
    selection::{Known, Selection},
    series::has_seconds,
    usage::{Counters, SelectionUsage, Usage},
};
use crate::{
    base::accounting::QueryAccounting,
    http::{self, Description, Reading},
    storage::{self, Control, SelectionRequest, StorageError, TierPlan, TimeBounds},
};
use netdata_agent::{Agent, ReadGroup, Stop};
use std::{cell::Cell, rc::Rc, sync::atomic::AtomicBool};

/// The Agent's data for one request.
pub(super) struct Store<'a> {
    pub(super) agent: Agent,
    /// The GUID of the only host to read, empty for all hosts.
    pub(super) host: &'a [u8],
    /// Another thread sets it to end the request. The control of the request has the same flag.
    pub(super) stop: &'a AtomicBool,
    /// Cursors keep every page in memory that can be read again.
    pub(super) pin_window: bool,
    pub(super) usage: Counters,
}

impl<'a> Store<'a> {
    pub(super) fn new(
        agent: Agent,
        host: &'a [u8],
        stop: &'a AtomicBool,
        pin_window: bool,
    ) -> Self {
        Self {
            agent,
            host,
            stop,
            pin_window,
            usage: Counters::default(),
        }
    }
}

impl http::Store for Store<'_> {
    type Provider<'a>
        = Provider<'a>
    where
        Self: 'a;

    fn provider<'a>(&'a self, reading: Reading, account: &'a QueryAccounting) -> Provider<'a> {
        Provider {
            store: self,
            reading,
            account,
        }
    }

    fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError> {
        let stop = Stop::new(self.stop, control.deadline);
        describe(self.agent, self.host, metric, &stop, visit)
    }

    fn usage(&self) -> Usage {
        self.usage.get()
    }
}

pub(super) struct Provider<'a> {
    store: &'a Store<'a>,
    reading: Reading,
    account: &'a QueryAccounting,
}

impl storage::Provider for Provider<'_> {
    type Query<'a>
        = Query<'a>
    where
        Self: 'a;

    fn open(&self, bounds: TimeBounds, control: &Control) -> Result<Query<'_>, StorageError> {
        let stop = Stop::new(self.store.stop, control.deadline);
        stop.check()?;
        Ok(Query {
            store: self.store,
            reading: self.reading,
            account: self.account,
            stop,
            bounds,
            has_seconds: has_seconds(bounds),
            plan: Cell::new(None),
            known: Rc::default(),
            group: ReadGroup::new(self.store.agent),
        })
    }
}

pub(super) struct Query<'a> {
    pub(super) store: &'a Store<'a>,
    pub(super) reading: Reading,
    pub(super) account: &'a QueryAccounting,
    pub(super) stop: Stop<'a>,
    pub(super) bounds: TimeBounds,
    /// Whether a sample can be in the bounds.
    pub(super) has_seconds: bool,
    pub(super) plan: Cell<Option<TierPlan>>,
    pub(super) known: Rc<Known>,
    /// The cursors of the query read ahead for each other.
    pub(super) group: ReadGroup,
}

impl Query<'_> {
    pub(super) fn count(&self, figure: impl FnOnce(&mut SelectionUsage) -> &mut u64) {
        if self.reading.count_selection {
            self.store
                .usage
                .add(1, |usage| figure(&mut usage.selection));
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
        self.stop.check()?;
        let mut matchers = request.matchers.iter().flatten();
        let names_only =
            self.reading.names_only && matchers.all(|matcher| matcher.name == super::labels::NAME);
        let matching = Matching::new(request.matchers, self.account);
        Ok(Selection::new(self, matching, names_only))
    }
}
