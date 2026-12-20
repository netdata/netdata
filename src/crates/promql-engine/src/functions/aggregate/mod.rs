// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregation operators.

pub(crate) mod aggregation;
pub(crate) mod count_values;
pub(crate) mod quantile_aggregate;
pub(crate) mod topk;
pub(crate) mod vector_sort;

use crate::base::accounting::{AccountedVec, MemoryKind, QueryAccounting};

/// The groups of a one-step aggregation in the order a present sample first reaches them.
///
/// Go numbers groups by their first series in the input matrix (`rangeEvalAgg`), which on a
/// one-step grid holds only the series with a sample at that step. Descriptors follow storage
/// order, so a group whose first stored series is absent would otherwise move ahead.
pub(crate) struct FirstPresent {
    reached: AccountedVec<u64>,
    order: AccountedVec<usize>,
}

impl FirstPresent {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            reached: AccountedVec::new(account, MemoryKind::Workspace),
            order: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }

    pub(crate) fn reach(&mut self, group: usize) {
        let (word, bit) = (group / 64, 1u64 << (group % 64));
        if self.reached.len() <= word {
            self.reached.resize(word + 1, 0);
        }
        if self.reached[word] & bit == 0 {
            self.reached[word] |= bit;
            self.order.push(group);
        }
    }

    pub(crate) fn order(&self) -> &[usize] {
        &self.order
    }

    pub(crate) fn clear(&mut self) {
        self.reached.clear();
        self.order.clear();
    }
}
