// SPDX-License-Identifier: GPL-3.0-or-later
//! Safe Rust types over the data of the Netdata Agent, for Rust code that is linked into the Agent and called from its
//! C code.
//!
//! A [`Host`] is the Agent's own machine, a child that streams to it, or a virtual node. It has contexts, which are the
//! kinds of charts (`system.cpu`). A [`Context`] has instances: the charts. An [`Instance`] has labels and metrics: the
//! dimensions of the chart. All of it is found from an [`Agent`]. The stored samples of a metric are a [`Series`], and a
//! [`Cursor`] reads them.
//!
//! This prints all charts of all hosts with their labels:
//! ```no_run
//! use netdata_agent::{Agent, Stop};
//! use std::{sync::atomic::AtomicBool, time::{Duration, Instant}};
//!
//! fn print_charts(agent: Agent, stop: &Stop<'_>) {
//!     for entry in agent.hosts() {
//!         // A host can be busy or gone. Who needs it tries again, see `Unavailable`.
//!         let Ok(host) = entry.open() else { continue };
//!         for chart in host.contexts().flat_map(|context| context.instances()) {
//!             let Ok((info, labels)) = chart.read(stop) else { continue };
//!             println!("{:?} of {:?} ({:?}):", info.name, host.name(), info.units);
//!             for label in labels.iter() {
//!                 println!("  {:?} = {:?}", label.name, label.value);
//!             }
//!         }
//!     }
//! }
//!
//! /// Called by C, on a thread that holds no lock and may wait.
//! #[unsafe(no_mangle)]
//! extern "C" fn my_feature_print_charts() {
//!     // Nobody sets this flag. Longer work has one that another thread can set.
//!     let (flag, deadline) = (AtomicBool::new(false), Instant::now() + Duration::from_secs(5));
//!     // SAFETY: C calls this between the start and the end of the Agent, as the comment above says.
//!     let agent = unsafe { Agent::attach() };
//!     print_charts(agent, &Stop::new(&flag, Some(deadline)));
//! }
//! ```
//!
//! This finds the newest value of a metric in the last minute:
//! ```no_run
//! use netdata_agent::{
//!     Agent, CursorOptions, Host, Metric, Next, ReadError, ReadGroup, Series, SeriesRequest, Stop,
//! };
//!
//! /// `metric` is one of `host`.
//! fn newest(
//!     agent: Agent,
//!     host: &Host,
//!     metric: &Metric,
//!     now_ms: i64,
//!     stop: &Stop<'_>,
//! ) -> Result<Option<f64>, ReadError> {
//!     // Without a UUID, nothing is stored.
//!     let Some(info) = metric.info() else { return Ok(None) };
//!     let (start_ms, end_ms) = (now_ms - 60_000, now_ms);
//!     let request = SeriesRequest {
//!         start_ms,
//!         end_ms,
//!         counter: info.counter,
//!         tier: None,
//!         resolution: None,
//!     };
//!     let Some(series) = Series::open(host, info.uuid, &request, stop)? else { return Ok(None) };
//!     let options = CursorOptions { start_ms, end_ms, pin_window: false, absolute: false };
//!     let mut cursor = series.cursor(&ReadGroup::new(agent), options);
//!     let mut newest = None;
//!     while let Ok(Next::Sample(sample)) = cursor.next(end_ms, stop) {
//!         newest = sample.value.or(newest);
//!     }
//!     cursor.error().map_or(Ok(newest), Err)
//! }
//! ```
//!
//! What a user should know:
//! - **The only `unsafe` is [`Agent::attach`]**, once for each call from C. Its comment has the conditions.
//! - **Hold for one request, never store.** A handle keeps its object and the parents of it, up to the open host. As
//!   long as it lives, the Agent cannot remove or archive the host, and puts off the clean-up of its charts. An
//!   [`Agent`] is for one call as well.
//! - **The data moves on.** Charts come and go during a walk, and names, titles, units and labels change at any time.
//!   What one call returns is of one moment; two calls can be of two. Ids and GUIDs never change.
//! - **Everything stays on its thread.** Another thread attaches by itself.
//! - **Two calls can wait for others.** [`HostEntry::open`] waits for the lock of the hosts, but not for a host that is busy.
//!   [`Instance::read`] may read labels from the Agent's database, and a [`Stop`] ends that early. No lock of the Agent
//!   is held between two calls.
//! - **Samples may come from the disk.** [`Series::open`] and the calls of a [`Cursor`] can read files, and a [`Stop`]
//!   ends that too. A [`Cursor`] keeps the files of the pages that it holds. The Agent can delete the others: a read then
//!   fails with [`ReadCause::Expired`].
//! - **Texts are bytes.** Nothing promises UTF-8.
//!
//! For tests, the feature `fake` has a small Agent in Rust: `fake::Fake`. How the crate is built, and how to add an
//! area of the Agent to it, is in its `AGENTS.md`.

// `sys` is private, so the compiler finds a declaration that no safe type uses. Such code fails a development build; a
// release build only warns, so a newer compiler that finds more cannot break a packaged build.
#![cfg_attr(
    all(
        debug_assertions,
        not(any(test, feature = "fake", feature = "agent-tests"))
    ),
    deny(
        dead_code,
        unused_imports,
        unused_macros,
        unfulfilled_lint_expectations
    )
)]
#![deny(
    clippy::missing_safety_doc,
    clippy::undocumented_unsafe_blocks,
    improper_ctypes,
    missing_docs,
    unreachable_pub,
    unsafe_op_in_unsafe_fn
)]

#[cfg(any(test, feature = "agent-tests"))]
pub mod cases;
mod contexts;
#[cfg(any(test, feature = "fake"))]
pub mod fake;
mod hosts;
mod labels;
mod stop;
mod storage;
#[expect(unreachable_pub, reason = "the module is private as a whole")]
pub(crate) mod sys;
#[cfg(test)]
mod tests;
mod text;
mod walk;

pub use contexts::{
    Context, Contexts, Instance, InstanceInfo, InstanceKey, Instances, Metric, MetricInfo, Metrics,
    Uuid,
};
pub use hosts::{Host, HostEntry, Hosts, Unavailable};
pub use labels::{Label, Labels, LabelsError};
pub use stop::{Interrupted, Stop};
pub use storage::{
    Cursor, CursorError, CursorOptions, CursorUsage, Next, ReadGroup, Resolution, Sample, Series,
    SeriesRequest, TIERS,
};
pub use sys::{
    Poll,
    storage::{ReadCause, ReadError},
};
pub use text::{Text, prometheus_name};

use std::marker::PhantomData;

/// The proof that the functions of the Agent may be called. Everything else is reached from it.
///
/// It stays on its thread:
/// ```compile_fail,E0277
/// fn send<T: Send>(_: T) {}
/// fn example(agent: netdata_agent::Agent) {
///     send(agent);
/// }
/// ```
/// ```no_run
/// fn keep<T>(_: T) {}
/// fn example(agent: netdata_agent::Agent) {
///     keep(agent);
/// }
/// ```
///
/// Safe code cannot make one:
/// ```compile_fail,E0133
/// fn example() -> netdata_agent::Agent {
///     netdata_agent::Agent::attach()
/// }
/// ```
/// ```no_run
/// fn example() -> netdata_agent::Agent {
///     unsafe { netdata_agent::Agent::attach() }
/// }
/// ```
#[derive(Clone, Copy)]
pub struct Agent(PhantomData<*mut u8>);

impl Agent {
    /// Starts to use the Agent on this thread. Code that C calls does it once for each call.
    ///
    /// # Safety
    /// From this call until the last value that was reached from this `Agent` is dropped, or the process ends:
    /// - The hosts and the storage engine are initialised, and neither is torn down.
    /// - Whenever code of this crate runs on this thread, the thread holds no lock of the Agent: not that of the hosts,
    ///   of a dictionary, a host, a chart or its labels. This includes a later call from C that finds a value kept from
    ///   this one.
    /// - The thread may wait for the lock of the hosts and for SQLite. The event loop of the ACLK and the metadata
    ///   thread may not.
    pub unsafe fn attach() -> Self {
        Self(PhantomData)
    }
}
