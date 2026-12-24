// SPDX-License-Identifier: GPL-3.0-or-later
//! Numbers that look random and are the same in each run.

pub(in crate::agent) struct Random(u64);

impl Random {
    pub(in crate::agent) fn new(seed: u64) -> Self {
        Self(seed)
    }

    /// Less than `end`.
    pub(in crate::agent) fn below(&mut self, end: usize) -> usize {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mixed = (self.0 ^ (self.0 >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        let mixed = (mixed ^ (mixed >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        ((mixed ^ (mixed >> 31)) % end as u64) as usize
    }

    pub(in crate::agent) fn pick<T: Copy>(&mut self, from: &[T]) -> T {
        from[self.below(from.len())]
    }
}
