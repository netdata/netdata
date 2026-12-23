// SPDX-License-Identifier: GPL-3.0-or-later
use std::convert::Infallible;

use crate::{base::accounting::QueryAccounting, model::label_hash};

/// Lookup metadata never determines the owner's traversal or equality rule.
pub(crate) struct PositionIndex {
    slots: Vec<u32>,
    // Without slots, zero is empty and a nonzero value is the singleton position + 1.
    // Allocated tables use the high bit for width and the remaining bits for count.
    state: usize,
}

const WIDE: usize = if usize::BITS > 32 {
    1 << (usize::BITS - 1)
} else {
    0
};

impl PositionIndex {
    pub(crate) fn new() -> Self {
        Self {
            slots: Vec::new(),
            state: 0,
        }
    }

    fn len(&self) -> usize {
        if self.slots.is_empty() {
            usize::from(self.state != 0)
        } else {
            self.state & !WIDE
        }
    }

    fn wide(&self) -> bool {
        !self.slots.is_empty() && self.state & WIDE != 0
    }

    fn wide_for(&self, position: usize) -> bool {
        usize::BITS > 32
            && (self.wide()
                || position >= u32::MAX as usize
                || (self.slots.is_empty() && self.state > u32::MAX as usize))
    }

    fn capacity(&self) -> usize {
        self.slots.len() >> usize::from(self.wide())
    }

    fn publish(&mut self, slots: Vec<u32>, count: usize, wide: bool) {
        debug_assert!(!slots.is_empty() && count & WIDE == 0);
        self.slots = slots;
        self.state = count | if wide { WIDE } else { 0 };
    }

    pub(crate) fn find(
        &self,
        hash: u64,
        mut matches: impl FnMut(usize) -> bool,
        account: &QueryAccounting,
    ) -> Option<usize> {
        let found = self.try_find(
            hash,
            |position| Ok::<_, Infallible>(matches(position)),
            account,
        );
        let Ok(found) = found;
        found
    }

    pub(crate) fn try_find<E>(
        &self,
        hash: u64,
        mut matches: impl FnMut(usize) -> Result<bool, E>,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, E> {
        if self.slots.is_empty() {
            if self.state == 0 {
                return Ok(None);
            }
            account.work(1);
            let position = self.state - 1;
            return Ok(matches(position)?.then_some(position));
        }
        if self.wide() {
            find::<true, E>(&self.slots, hash, matches, account)
        } else {
            find::<false, E>(&self.slots, hash, matches, account)
        }
    }

    pub(crate) fn next_capacity_for_insert(&self) -> Option<usize> {
        if self.len() == 0 {
            None
        } else if self.slots.is_empty() {
            Some(4)
        } else {
            let capacity = self.capacity();
            let maximum = capacity / 3 * 2 + capacity % 3 * 2 / 3;
            (self.len() == maximum).then(|| {
                capacity
                    .checked_mul(2)
                    .expect("position index capacity overflow")
            })
        }
    }

    pub(crate) fn insert_new(
        &mut self,
        hash: u64,
        position: usize,
        mut hash_of: impl FnMut(usize) -> u64,
        account: &QueryAccounting,
    ) {
        if self.len() == 0 {
            self.state = encoded(position);
            return;
        }
        let count = self.len();
        let wide = self.wide_for(position);
        if let Some(capacity) = self.next_capacity_for_insert() {
            let slots = if wide {
                self.rebuild::<true>(capacity, hash, position, &mut hash_of, account)
            } else {
                self.rebuild::<false>(capacity, hash, position, &mut hash_of, account)
            };
            self.publish(slots, count + 1, wide);
        } else if wide && !self.wide() {
            // Width alone must not rehash or change the physical probe order.
            let mut slots = self.widen(account);
            insert::<true>(&mut slots, hash, position, account);
            self.publish(slots, count + 1, true);
        } else {
            if wide {
                insert::<true>(&mut self.slots, hash, position, account);
            } else {
                insert::<false>(&mut self.slots, hash, position, account);
            }
            self.state += 1;
        }
    }

    // Share cold growth loops across callback owners.
    #[inline(never)]
    fn rebuild<const WIDE_SLOTS: bool>(
        &self,
        capacity: usize,
        hash: u64,
        position: usize,
        hash_of: &mut dyn FnMut(usize) -> u64,
        account: &QueryAccounting,
    ) -> Vec<u32> {
        let mut slots = empty_slots::<WIDE_SLOTS>(capacity, account);
        self.visit_positions(account, |prior| {
            insert::<WIDE_SLOTS>(&mut slots, hash_of(prior), prior, account)
        });
        insert::<WIDE_SLOTS>(&mut slots, hash, position, account);
        slots
    }

    fn widen(&self, account: &QueryAccounting) -> Vec<u32> {
        debug_assert!(!self.slots.is_empty() && !self.wide());
        let mut slots = empty_slots::<true>(self.slots.len(), account);
        for (position, &value) in self.slots.iter().enumerate() {
            account.work(1);
            set_value::<true>(&mut slots, position, value as usize);
        }
        slots
    }

    fn visit_positions(&self, account: &QueryAccounting, mut visit: impl FnMut(usize)) {
        if self.slots.is_empty() {
            if self.state != 0 {
                account.work(1);
                visit(self.state - 1);
            }
        } else if self.wide() {
            visit_slots::<true>(&self.slots, account, visit);
        } else {
            visit_slots::<false>(&self.slots, account, visit);
        }
    }
}

fn encoded(position: usize) -> usize {
    position
        .checked_add(1)
        .expect("position index ordinal overflow")
}

fn value<const WIDE_SLOTS: bool>(slots: &[u32], position: usize) -> usize {
    if WIDE_SLOTS {
        (u64::from(slots[position * 2]) | (u64::from(slots[position * 2 + 1]) << 32)) as usize
    } else {
        slots[position] as usize
    }
}

fn set_value<const WIDE_SLOTS: bool>(slots: &mut [u32], position: usize, value: usize) {
    if WIDE_SLOTS {
        slots[position * 2] = value as u32;
        slots[position * 2 + 1] = ((value as u64) >> 32) as u32;
    } else {
        slots[position] = value as u32;
    }
}

fn visit_slots<const WIDE_SLOTS: bool>(
    slots: &[u32],
    account: &QueryAccounting,
    mut visit: impl FnMut(usize),
) {
    for position in 0..slots.len() >> usize::from(WIDE_SLOTS) {
        account.work(1);
        let value = value::<WIDE_SLOTS>(slots, position);
        if value != 0 {
            visit(value - 1);
        }
    }
}

fn find<const WIDE_SLOTS: bool, E>(
    slots: &[u32],
    hash: u64,
    mut matches: impl FnMut(usize) -> Result<bool, E>,
    account: &QueryAccounting,
) -> Result<Option<usize>, E> {
    let mask = (slots.len() >> usize::from(WIDE_SLOTS)) - 1;
    let mut slot = label_hash::avalanche(hash) as usize & mask;
    loop {
        account.work(1);
        let value = value::<WIDE_SLOTS>(slots, slot);
        if value == 0 {
            return Ok(None);
        }
        let position = value - 1;
        if matches(position)? {
            return Ok(Some(position));
        }
        slot = (slot + 1) & mask;
    }
}

fn empty_slots<const WIDE_SLOTS: bool>(count: usize, account: &QueryAccounting) -> Vec<u32> {
    let mut slots = Vec::with_capacity(
        count
            .checked_mul(if WIDE_SLOTS { 2 } else { 1 })
            .expect("position index capacity overflow"),
    );
    let mut filled = 0;
    while filled < count {
        let amount = (count - filled).min(64);
        account.work(amount as u64);
        slots.extend_from_slice(&[0; 64][..amount]);
        if WIDE_SLOTS {
            slots.extend_from_slice(&[0; 64][..amount]);
        }
        filled += amount;
    }
    slots
}

fn insert<const WIDE_SLOTS: bool>(
    slots: &mut [u32],
    hash: u64,
    position: usize,
    account: &QueryAccounting,
) {
    let mask = (slots.len() >> usize::from(WIDE_SLOTS)) - 1;
    let mut slot = label_hash::avalanche(hash) as usize & mask;
    loop {
        account.work(1);
        if value::<WIDE_SLOTS>(slots, slot) == 0 {
            set_value::<WIDE_SLOTS>(slots, slot, encoded(position));
            return;
        }
        slot = (slot + 1) & mask;
    }
}

pub(crate) struct SignatureIndex {
    positions: PositionIndex,
    dense: bool,
}

impl SignatureIndex {
    pub(crate) fn new() -> Self {
        Self {
            positions: PositionIndex::new(),
            dense: false,
        }
    }

    pub(crate) fn find(
        &self,
        signature: usize,
        key_of: impl Fn(usize) -> usize,
        account: &QueryAccounting,
    ) -> Option<usize> {
        if self.dense {
            account.work(1);
            let value = if self.positions.wide() {
                value::<true>(&self.positions.slots, signature)
            } else {
                value::<false>(&self.positions.slots, signature)
            };
            (value != 0).then(|| value - 1)
        } else {
            self.positions.find(
                signature as u64,
                |position| key_of(position) == signature,
                account,
            )
        }
    }

    pub(crate) fn insert_new(
        &mut self,
        signature: usize,
        position: usize,
        domain: usize,
        key_of: impl Fn(usize) -> usize,
        account: &QueryAccounting,
    ) {
        if self.dense {
            account.work(1);
            if self.positions.wide_for(position) && !self.positions.wide() {
                let mut slots = self.positions.widen(account);
                set_value::<true>(&mut slots, signature, encoded(position));
                self.positions
                    .publish(slots, self.positions.len() + 1, true);
            } else {
                if self.positions.wide() {
                    set_value::<true>(&mut self.positions.slots, signature, encoded(position));
                } else {
                    set_value::<false>(&mut self.positions.slots, signature, encoded(position));
                }
                self.positions.state += 1;
            }
            return;
        }
        if self
            .positions
            .next_capacity_for_insert()
            .is_some_and(|capacity| domain <= capacity)
        {
            // Promotion must not exceed the sparse allocation this insertion already needs.
            let wide = self.positions.wide_for(position);
            let slots = if wide {
                self.dense_slots::<true>(signature, position, domain, &key_of, account)
            } else {
                self.dense_slots::<false>(signature, position, domain, &key_of, account)
            };
            let count = self.positions.len();
            self.positions.publish(slots, count + 1, wide);
            self.dense = true;
            return;
        }
        self.positions.insert_new(
            signature as u64,
            position,
            |prior| key_of(prior) as u64,
            account,
        )
    }

    #[inline(never)]
    fn dense_slots<const WIDE_SLOTS: bool>(
        &self,
        signature: usize,
        position: usize,
        domain: usize,
        key_of: &dyn Fn(usize) -> usize,
        account: &QueryAccounting,
    ) -> Vec<u32> {
        let mut slots = empty_slots::<WIDE_SLOTS>(domain, account);
        self.positions.visit_positions(account, |prior| {
            account.work(1);
            set_value::<WIDE_SLOTS>(&mut slots, key_of(prior), encoded(prior));
        });
        account.work(1);
        set_value::<WIDE_SLOTS>(&mut slots, signature, encoded(position));
        slots
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn full_width_singletons_and_positions_survive_collisions_and_growth() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut index = PositionIndex::new();
        let positions = [usize::MAX - 1, usize::MAX / 2, 0, 7, 17, 32, 64];
        for (count, &position) in positions.iter().enumerate() {
            index.insert_new(0, position, |_| 0, &account);
            assert_eq!(index.len(), count + 1);
            if count == 0 {
                assert!(index.slots.is_empty());
                assert!(!index.wide());
            }
        }
        for &position in positions.iter().rev() {
            assert_eq!(
                index.find(0, |prior| prior == position, &account),
                Some(position)
            );
        }
        assert_eq!(index.wide(), usize::BITS > 32);
        assert_eq!(size_of::<PositionIndex>(), size_of::<(Vec<usize>, usize)>());
    }

    #[cfg(target_pointer_width = "64")]
    #[test]
    fn encoded_u32_boundary_grows_losslessly_and_preserves_rehash_order() {
        for positions in [[u32::MAX as usize - 1, 7], [7, u32::MAX as usize - 1]] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let mut index = PositionIndex::new();
            for position in positions {
                index.insert_new(0, position, |_| 0, &account);
            }
            assert!(!index.wide());
            assert_eq!(index.capacity(), 4);
            let mut visited = Vec::new();
            index.insert_new(
                0,
                u32::MAX as usize,
                |prior| {
                    visited.push(prior);
                    0
                },
                &account,
            );
            assert_eq!(visited, positions);
            assert!(index.wide());
            assert_eq!(index.capacity(), 8);
            assert_eq!(index.len(), 3);
            for position in positions.into_iter().chain([u32::MAX as usize]) {
                assert_eq!(index.find(0, |p| p == position, &account), Some(position));
            }
        }
    }

    #[cfg(target_pointer_width = "64")]
    #[test]
    fn width_only_promotion_preserves_bucket_offsets_without_rehashing() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut index = PositionIndex::new();
        for position in 0..3 {
            index.insert_new(0, position, |_| 0, &account);
        }
        let before = index.slots.to_vec();
        index.insert_new(
            0,
            u32::MAX as usize,
            |_| panic!("width-only promotion must not rehash"),
            &account,
        );
        assert!(index.wide());
        assert_eq!(index.capacity(), before.len());
        assert_eq!(index.len(), 4);
        for (slot, &prior) in before.iter().enumerate().filter(|(_, v)| **v != 0) {
            assert_eq!(value::<true>(&index.slots, slot), prior as usize);
        }
        let mut visited = Vec::new();
        assert_eq!(
            index.find(
                0,
                |p| {
                    visited.push(p);
                    false
                },
                &account
            ),
            None
        );
        assert_eq!(visited, [0, 1, 2, u32::MAX as usize]);
    }

    #[test]
    fn dense_promotion_retains_a_high_singleton_and_signature_offsets() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut index = SignatureIndex::new();
        let high = usize::MAX - 1;
        index.insert_new(2, high, 3, |_| 2, &account);
        assert!(index.positions.slots.is_empty());
        index.insert_new(0, 0, 3, |_| 2, &account);
        assert!(index.dense);
        assert_eq!(index.positions.capacity(), 3);
        assert_eq!(index.find(2, |_| unreachable!(), &account), Some(high));
        assert_eq!(index.find(0, |_| unreachable!(), &account), Some(0));
        assert_eq!(index.find(1, |_| unreachable!(), &account), None);
        index.insert_new(1, 1, 3, |_| unreachable!(), &account);
        assert_eq!(index.positions.len(), 3);
    }

    #[cfg(target_pointer_width = "64")]
    #[test]
    fn dense_width_promotion_keeps_non_power_of_two_offsets() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut index = SignatureIndex::new();
        let signatures = [2, 0, 4];
        for (position, signature) in signatures.into_iter().enumerate() {
            index.insert_new(signature, position, 5, |p| signatures[p], &account);
        }
        assert!(index.dense && !index.positions.wide());
        index.insert_new(1, u32::MAX as usize, 5, |_| unreachable!(), &account);
        assert!(index.positions.wide());
        assert_eq!(index.positions.len(), 4);
        for (position, signature) in signatures.into_iter().enumerate() {
            assert_eq!(
                index.find(signature, |_| unreachable!(), &account),
                Some(position)
            );
        }
        assert_eq!(
            index.find(1, |_| unreachable!(), &account),
            Some(u32::MAX as usize)
        );
        assert_eq!(index.find(3, |_| unreachable!(), &account), None);
    }

    #[test]
    fn collided_positions_keep_original_predicates_and_first_writer() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut index = PositionIndex::new();
        assert_eq!(index.find(0, |_| true, &account), None);
        for position in (0..128).rev() {
            assert_eq!(index.find(0, |prior| prior == position, &account), None);
            index.insert_new(0, position, |_| 0, &account);
        }
        for position in 0..128 {
            assert_eq!(
                index.find(0, |prior| prior == position, &account),
                Some(position)
            );
        }
        assert_eq!(index.find(0, |prior| prior == 127, &account), Some(127));
    }

    #[test]
    fn active_slots_promote_only_to_a_smaller_table() {
        for (unique, domain, slots) in [
            (1, 4096, 0),
            (32, 4096, 64),
            (64, 64, 64),
            (85, 85, 85),
            (86, 86, 86),
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let mut index = SignatureIndex::new();
            for position in 0..unique {
                assert_eq!(index.find(position, |prior| prior, &account), None);
                index.insert_new(position, position, domain, |prior| prior, &account);
            }
            for position in 0..unique {
                assert_eq!(
                    index.find(position, |prior| prior, &account),
                    Some(position)
                );
            }
            assert_eq!(index.positions.slots.len(), slots);
        }
    }
}
