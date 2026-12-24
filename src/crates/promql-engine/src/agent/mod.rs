// SPDX-License-Identifier: GPL-3.0-or-later
//! The Agent as a data source of the PromQL engine, through the crate `netdata-agent`. Nothing here knows the HTTP API.
mod describe;
mod errors;
pub(crate) mod labels;
pub(crate) mod matching;
pub(crate) mod selection;
pub(crate) mod series;
pub(crate) mod store;
pub(crate) mod usage;

pub(crate) use store::{Description, Provider, Reading, Store};
