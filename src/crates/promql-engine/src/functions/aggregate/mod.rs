// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregation operators.

pub(crate) mod aggregation;
pub(crate) mod count_values;
pub(crate) mod quantile_aggregate;
pub(crate) mod topk;
pub(crate) mod vector_sort;

use crate::{
    base::accounting::{AccountedVec, MemoryKind, QueryAccounting},
    storage::{Control, Interrupted},
};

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

/// What one step of a ranking or a quantile keeps for each group that has a sample. A query can know
/// many more groups than have a sample at one step, so the step does not visit the others.
pub(crate) struct StepGroups<T> {
    /// By group: its place in `reached` (`usize::MAX`: no sample yet).
    places: AccountedVec<usize>,
    /// In the order of the first samples, each with its group.
    reached: AccountedVec<(usize, T)>,
}

impl<T> StepGroups<T> {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            places: AccountedVec::new(account, MemoryKind::Workspace),
            reached: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }

    /// `group` has a sample. Gives its place.
    pub(crate) fn reach(&mut self, group: usize, empty: impl FnOnce() -> T) -> usize {
        if self.places.len() <= group {
            self.places.resize(group + 1, usize::MAX);
        }
        if self.places[group] == usize::MAX {
            self.places[group] = self.reached.len();
            self.reached.push((group, empty()));
        }
        self.places[group]
    }

    pub(crate) fn len(&self) -> usize {
        self.reached.len()
    }

    /// Each group with what the step kept for it: in the order of the first samples if
    /// `follow_presence`, as a one-step evaluation must, or else in the order of the groups.
    pub(crate) fn finish(
        mut self,
        follow_presence: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<(usize, T)>, Interrupted> {
        if !follow_presence && !self.reached.is_sorted_by_key(|(group, _)| *group) {
            crate::support::heap_sort::sort(&mut self.reached, control, account, |a, b| {
                a.0.cmp(&b.0)
            })?;
        }
        Ok(self.reached)
    }
}

impl<T> std::ops::Index<usize> for StepGroups<T> {
    type Output = T;
    fn index(&self, place: usize) -> &T {
        &self.reached[place].1
    }
}
impl<T> std::ops::IndexMut<usize> for StepGroups<T> {
    fn index_mut(&mut self, place: usize) -> &mut T {
        &mut self.reached[place].1
    }
}
