// SPDX-License-Identifier: GPL-3.0-or-later
//! What the cases of `src/cases.rs` need from the Agent, only for builds with the feature `agent-tests`: a C file with
//! tests implements it over the real data, and the fake Agent over its own.

/// One change of the Agent's data. Ids and names are complete here: the chart `live` of the type `cases` is
/// `cases.live`.
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum CasesStep {
    /// Does `Remove`, and then makes the data, which is the same each time. Returns false when the old host is pinned.
    ///
    /// - one host with the GUID `ca5e0000-0000-4000-8000-000000000001` and the name `cases`, with its contexts loaded,
    ///   and with the labels `site`=`lab` and `rack`=`7`;
    /// - in it the context `cases.main` with three instances, in this order:
    ///   1. `cases.live`, a chart with the name `cases.live_name`, the title `A live chart`, the units `things/s` and
    ///      the labels `l00`=`v00`, `l01`=`v01` and so on to `l39`=`v39`. Its metrics are `up`, a counter with the name
    ///      `Up`, then `level`, a gauge with the name `Level`, and then `share`, a gauge with the name `Share` that is
    ///      collected as a percentage of the growth of its chart;
    ///   2. `cases.plain`, a chart with the name `cases.plain`, empty units and the gauge `one`;
    ///   3. `cases.archived`, an instance without a chart, with the gauge `old`. Its label `place`=`shelf` is in the
    ///      database and not in memory;
    /// - and then the context `cases.other` with the chart `cases.second` and its gauge `one`.
    ///
    /// Hosts and charts may have more labels, and the Agent may have more hosts. Each metric has an own UUID. Nothing
    /// has the flag of `nd_agent_context_seen_without_data`.
    Make,
    /// Removes the host and all of its data, and undoes the other steps. Returns false when the host is pinned, and
    /// then does nothing. Returns true when there is no host.
    Remove,
    /// `Remove` and `Make`, so there is another host with the same GUID. Returns false when the host is pinned.
    Replace,
    /// Starts to remove the host, and stops before anything happens: takes the lock that a removal needs. Returns false
    /// when the host is pinned.
    BeginRemoval,
    /// Gives up that removal.
    EndRemoval,
    /// The contexts of the host count as not loaded yet.
    ContextsLoading,
    /// The contexts of the host count as not loadable.
    ContextsFailed,
    /// The contexts of the host count as loaded again.
    ContextsLoaded,
    /// Deletes the context `cases.main` with its instances and metrics.
    DeleteContext,
    /// Deletes the metric `up` of `cases.live`.
    DeleteMetric,
    /// Adds the gauge `late` to `cases.live`, after its other metrics.
    AddMetric,
    /// Gives `cases.live` the name `cases.live_new`, the title `A new title`, the units `other` and, for the label
    /// `l00`, the value `new`.
    ChangeTexts,
    /// The database fails when the labels of a chart are read from it.
    BreakLabels,
    /// Sets the flag of `nd_agent_context_seen_without_data` on `cases.main`, on `cases.live` and on `up`.
    MarkWithoutData,
    /// Takes the UUID from the metric `level` of `cases.live`.
    TakeUuid,
    /// Adds the context `cases.samples` with the chart `cases.samples`, whose metrics have stored samples. Those with
    /// `gauge` in the name are gauges, and the others are counters. A page in the new format has the start of its
    /// counter, one in the old format has not.
    ///
    /// Second 1 is 1,700,002,801.
    /// - `native`, `legacy`, `legacy_negative`, `reset_gap` and `mixed` have the seconds 1 to 1028 in tier 0, on pages of
    ///   4 slots, and count 2 in each second. `native` is new and `legacy` is old. `legacy_negative` is old and counts
    ///   -2. `mixed` is old up to second 16, and then new. `reset_gap` is new, starts again at the seconds 69 and 73, and
    ///   has no value at 73.
    /// - `partial_native`, which is new, and `partial_legacy`, which is old, have only four slots in tier 1, at the seconds
    ///   10, 20, 30 and 40. Each has the sum 20 of 10 samples, but the last one says that it is made of no samples. In
    ///   the new format such a slot cannot be read.
    /// - `seam` is old. Tier 1 has the seconds 10, 20 and so on to 60, each with 10 samples of the value 1. Tier 0 has the
    ///   seconds 52 to 55, 62, 63, 70 and 71 with the value 1.
    /// - `cost_native`, `cost_legacy` and `cost_gauge` have the seconds 1 to 256 in tier 0, on one page, and the value 2 in
    ///   each second. `cost_native` is new, the others are old.
    /// - `tiers_gauge` and `tiers_counter` are old. Tier 0 has the seconds 1 to 85 with the value 1, and tier 1 has the
    ///   seconds 30, 40, 50 and 60, each with 10 samples of the value 3.
    /// - `changed_gauge` and `changed_counter` differ from them in tier 1: one page has the seconds 30, 35 and 40, each
    ///   with 5 samples, and the next one has the seconds 50 and 60, each with 10 samples.
    /// - `empty_gauge`, `empty_native` and `empty_legacy` have the seconds 1 to 256 in tier 0, on one page. Second `n` has
    ///   the value `1 + n % 5`. The multiples of 37, and the seconds 41 and 120, have no value. The counters start again at
    ///   second 90. `empty_native`, which is new, does so also at 41 and 120: in the old format, a slot without a value
    ///   cannot say it.
    /// - `boundary_native`, which is new, and `boundary_legacy`, which is old, have in tier 1 the seconds 10, 20 and so on
    ///   to 60, each with 10 samples of the value 2. Tier 0 has the seconds 52 to 90 with the value 3, and a page of it
    ///   ends at each multiple of 8.
    /// - `three_tiers` has in tier 2 the seconds 30, 60 and 90, each with 30 samples of the value 1, in the new format. The
    ///   others are old: tier 1 has the seconds 70, 80 and so on to 120, each with 10 samples of the value -1, and tier 0
    ///   has the seconds 102 to 130 with the value -1.
    /// - `mean_gauge` has only tier 1, with the seconds 10, 20 and so on to 400, each with 10 samples of the value `n / 10`.
    ///   The multiples of 110 have no value. The multiples of 70 have a sum, and say that it is made of no samples.
    /// - `holes_gauge` is in tier 0. Each second `n` from 1 to 200 has the value `n`, but 41 to 49, 91 to 99, 141 to 149 and
    ///   191 to 199 are missing.
    AddSamples,
    /// Takes one page of `native` out of the page cache. Returns false when a cursor holds it.
    EvictPage,
}

unsafe extern "C" {
    /// Does one step on the thread of the caller. Returns false when it cannot, and the case then fails.
    ///
    /// The case may hold handles while it calls this, but no lock. `page` is for `EvictPage`, and 0 is the first one.
    pub fn nd_agent_cases_step(step: CasesStep, page: u32) -> bool;
}
