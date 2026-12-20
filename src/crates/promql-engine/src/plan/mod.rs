// SPDX-License-Identifier: GPL-3.0-or-later
//! Query preparation, catalog, bounds and evaluation rules.

pub mod evaluator;
pub(crate) mod evaluator_order;
pub(crate) mod evaluator_roster;
pub(crate) mod query_bounds;
pub(crate) mod query_catalog;
pub(crate) mod query_preparation;
pub(crate) mod query_scopes;
pub mod query_time;
