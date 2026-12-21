// SPDX-License-Identifier: GPL-3.0-or-later
//! Interruptible, accounted heap sort for metadata.
use crate::{
    base::accounting::QueryAccounting,
    storage::{Control, Interrupted},
};
use std::cmp::Ordering;

/// Metadata sorting is interruptible and uses no retained auxiliary array.
pub(crate) fn sort<T>(
    values: &mut [T],
    control: &Control,
    account: &QueryAccounting,
    compare: impl FnMut(&T, &T) -> Ordering,
) -> Result<(), Interrupted> {
    sort_with(values, Some(control), Some(account), compare)
}

pub(crate) fn sort_with<T>(
    values: &mut [T],
    control: Option<&Control>,
    account: Option<&QueryAccounting>,
    mut compare: impl FnMut(&T, &T) -> Ordering,
) -> Result<(), Interrupted> {
    sort_by_with(values, control, account, |left, right| {
        Ok(compare(left, right))
    })
}

pub(crate) fn sort_by_with<T>(
    values: &mut [T],
    control: Option<&Control>,
    account: Option<&QueryAccounting>,
    mut compare: impl FnMut(&T, &T) -> Result<Ordering, Interrupted>,
) -> Result<(), Interrupted> {
    fn check(
        control: Option<&Control>,
        account: Option<&QueryAccounting>,
    ) -> Result<(), Interrupted> {
        if let Some(control) = control {
            control.check()?;
        }
        if let Some(account) = account {
            account.work(1);
        }
        Ok(())
    }
    fn sift<T>(
        values: &mut [T],
        mut root: usize,
        end: usize,
        control: Option<&Control>,
        account: Option<&QueryAccounting>,
        compare: &mut impl FnMut(&T, &T) -> Result<Ordering, Interrupted>,
    ) -> Result<(), Interrupted> {
        loop {
            check(control, account)?;
            let child = root * 2 + 1;
            if child >= end {
                return Ok(());
            }
            let largest = if child + 1 < end && compare(&values[child], &values[child + 1])?.is_lt()
            {
                child + 1
            } else {
                child
            };
            if !compare(&values[root], &values[largest])?.is_lt() {
                return Ok(());
            }
            values.swap(root, largest);
            root = largest;
        }
    }
    if let Some(control) = control {
        control.check()?;
    }
    for root in (0..values.len() / 2).rev() {
        sift(values, root, values.len(), control, account, &mut compare)?;
    }
    for end in (1..values.len()).rev() {
        values.swap(0, end);
        sift(values, 0, end, control, account, &mut compare)?;
    }
    Ok(())
}
