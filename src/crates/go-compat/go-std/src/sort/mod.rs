// SPDX-License-Identifier: GPL-3.0-or-later
//! Go's `sort.Sort` and `container/heap`: the same comparisons and swaps, so items that compare equal end in the same
//! order. A [`Program`] is a sort that its caller drives one step at a time.
use std::cmp::Ordering;

mod program;

pub use program::{Operation, Program, physical_index};

/// Sorts with a comparison that cannot fail; see [`try_sort_by_with`].
pub fn sort_by_with<T, E>(
    data: &mut [T],
    compare: impl Fn(&T, &T) -> Ordering,
    poll: impl FnMut() -> Result<(), E>,
) -> Result<(), E> {
    try_sort_by_with(data, |left, right| Ok(compare(left, right)), poll)
}

/// Sorts `data` and calls `poll` before each step. An error of `poll` or `compare` ends the sort and leaves every item in
/// `data`, in some order.
pub fn try_sort_by_with<T, E>(
    data: &mut [T],
    mut compare: impl FnMut(&T, &T) -> Result<Ordering, E>,
    mut poll: impl FnMut() -> Result<(), E>,
) -> Result<(), E> {
    run_program(
        data,
        Program::sort(data.len() as u64),
        &mut compare,
        &mut poll,
    )
}

fn run_program<T, E>(
    data: &mut [T],
    mut program: Program,
    compare: &mut impl FnMut(&T, &T) -> Result<Ordering, E>,
    poll: &mut impl FnMut() -> Result<(), E>,
) -> Result<(), E> {
    let mut reply = None;
    loop {
        poll()?;
        match program.next(reply.take()) {
            Operation::Step => (),
            Operation::Less(a, b) => {
                let (a, b) = (physical_index(a, data.len()), physical_index(b, data.len()));
                reply = Some(compare(&data[a], &data[b])?.is_lt());
            }
            Operation::Swap(a, b) => {
                let (a, b) = (physical_index(a, data.len()), physical_index(b, data.len()));
                data.swap(a, b);
            }
            Operation::Done => return Ok(()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn interruption_in_each_sort_phase_preserves_items() {
        for phase in [
            "insertion",
            "partial",
            "partition",
            "equal",
            "heap",
            "reverse",
            "patterns",
        ] {
            let mut data: Vec<_> = (0..64usize)
                .map(|ordinal| (64 - ordinal, ordinal))
                .collect();
            let mut visits = 0;
            let mut poll = || {
                visits += 1;
                if visits == 2 { Err("stop") } else { Ok(()) }
            };
            let mut compare = |a: &(usize, usize), b: &(usize, usize)| Ok(a.0.cmp(&b.0));
            let result = run_program(
                &mut data,
                Program::phase(phase, 64, 32),
                &mut compare,
                &mut poll,
            );
            assert_eq!(result, Err("stop"), "{phase}");
            assert_eq!(visits, 2, "{phase}");
            let mut present = 0u64;
            for &(bound, ordinal) in &data {
                assert!(ordinal < 64);
                assert_eq!(bound, 64 - ordinal);
                assert_eq!(present & (1 << ordinal), 0);
                present |= 1 << ordinal;
            }
            assert_eq!(present, u64::MAX);
        }
    }

    #[test]
    fn an_error_of_the_first_poll_comes_before_comparison_or_mutation() {
        let mut data = [2, 1];
        assert_eq!(
            sort_by_with(&mut data, |_, _| unreachable!(), || Err("stop")),
            Err("stop"),
        );
        assert_eq!(data, [2, 1]);
    }

    #[test]
    fn a_large_sort_polls_and_keeps_every_item() {
        let mut data: Vec<_> = (0..100_000usize)
            .map(|ordinal| (((ordinal as u64 * 65537) % 100_003) as usize, ordinal))
            .collect();
        let mut polls = 0;
        sort_by_with(
            &mut data,
            |a, b| a.0.cmp(&b.0),
            || {
                polls += 1;
                Ok::<_, std::convert::Infallible>(())
            },
        )
        .unwrap();
        assert!(polls >= data.len());
        assert!(data.windows(2).all(|items| items[0].0 < items[1].0));
        for &(bound, ordinal) in &data {
            assert_eq!(bound, ((ordinal as u64 * 65537) % 100_003) as usize);
        }
    }
}
