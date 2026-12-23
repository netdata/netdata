// SPDX-License-Identifier: GPL-3.0-or-later
//! Heap sort for metadata: in place, and it counts its steps.
use crate::base::accounting::QueryAccounting;
use std::cmp::Ordering;

pub(crate) fn sort<T>(
    values: &mut [T],
    account: &QueryAccounting,
    mut compare: impl FnMut(&T, &T) -> Ordering,
) {
    fn sift<T>(
        values: &mut [T],
        mut root: usize,
        end: usize,
        account: &QueryAccounting,
        compare: &mut impl FnMut(&T, &T) -> Ordering,
    ) {
        loop {
            account.work(1);
            let child = root * 2 + 1;
            if child >= end {
                return;
            }
            let largest = if child + 1 < end && compare(&values[child], &values[child + 1]).is_lt()
            {
                child + 1
            } else {
                child
            };
            if !compare(&values[root], &values[largest]).is_lt() {
                return;
            }
            values.swap(root, largest);
            root = largest;
        }
    }
    for root in (0..values.len() / 2).rev() {
        sift(values, root, values.len(), account, &mut compare);
    }
    for end in (1..values.len()).rev() {
        values.swap(0, end);
        sift(values, 0, end, account, &mut compare);
    }
}
