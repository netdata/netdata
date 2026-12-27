// SPDX-License-Identifier: GPL-3.0-or-later
//! The parts of Go's standard library whose exact results PromQL answers depend on, as Go 1.27.1 computes them on
//! AMD64: math functions to the last bit, the text of numbers, the order that a sort gives equal items, and dates.
//! See NOTICE in the directory above for the sources.
pub mod math;
pub mod sort;
pub mod strconv;
pub mod time;
