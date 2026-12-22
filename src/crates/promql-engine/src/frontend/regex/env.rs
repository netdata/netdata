// SPDX-License-Identifier: GPL-3.0-or-later
//! The engine items the Go-compatible regex code uses: the query's work counter, cancellation, the
//! cooperative work helper and Go UTF-8 decoding. The regex files import them from here, so this list is the
//! regex code's whole dependency on the rest of the engine, except that `string.rs` calls
//! `crate::frontend::unicode::is_print` by its full path.
pub(super) use crate::base::accounting::QueryAccounting;
pub(super) use crate::frontend::{quote::decode_rune, work::Work};
pub(super) use crate::storage::{Control, Interrupted};
