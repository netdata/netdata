//! The breakdown of one aggregate by a grouping field, or of two
//! compared: the largest groups listed, the rest summed.
//!
//! Pinned semantics:
//!
//! - **Listed**: at most `max_groups` values, those with the largest
//!   `max(current total, baseline total)`; ordered by current total
//!   descending, then baseline total descending, then value. A value only
//!   the baseline holds is a candidate with zeros on the current side.
//! - **Other**: every row not in a listed group — the groups the cut
//!   dropped and the rows of the values an aggregate did not track
//!   ([`Groups::untracked`]) — as one sum per side. `count` is the number
//!   of distinct tracked values the cut dropped (of either side); the
//!   untracked values are not counted, as nothing holds them.
//! - **Exact sums**: on each side, the listed totals plus the other total
//!   are the aggregate's total, and the listed series plus the other
//!   series are its timeline, bucket by bucket.
//! - **Series**: every series has `buckets` entries.
//!
//! Sums saturate at the `i64` range, as the aggregate's do.

use std::cmp::Reverse;

use super::aggregate::{GroupSum, Groups};

/// The rows outside the listed groups, together.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OtherGroups {
    pub total: i64,
    pub rows: u64,
    /// The value per bucket.
    pub series: Vec<i64>,
    /// The distinct tracked values folded here.
    pub count: u64,
    /// The baseline's total; `None` without a baseline.
    pub baseline_total: Option<i64>,
}

/// A breakdown in columnar form: one entry per listed group in every
/// array. See the module docs.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Breakdown {
    /// Per group: the field's value (the empty string: rows without the
    /// field).
    pub values: Vec<String>,
    /// Per group: the sum of its rows' values.
    pub total: Vec<i64>,
    /// Per group: its rows.
    pub rows: Vec<u64>,
    /// Per group: its value per bucket.
    pub series: Vec<Vec<i64>>,
    /// Per group: the baseline's total; `None` without a baseline.
    pub baseline_total: Option<Vec<i64>>,
    pub other: OtherGroups,
    /// A side held more distinct values than it tracks.
    pub truncated: bool,
}

/// List the `max_groups` largest groups of `current`, compared with
/// `baseline` when given, and sum the rest. Every series is `buckets`
/// long. See the module docs for the pinned semantics.
pub fn breakdown(
    current: Groups,
    baseline: Option<Groups>,
    max_groups: usize,
    buckets: usize,
) -> Breakdown {
    let with_baseline = baseline.is_some();
    let mut baseline = baseline.unwrap_or_default();
    let truncated = current.truncated || baseline.truncated;

    // Every value of either side: its current sum and baseline total.
    let mut groups: Vec<(String, GroupSum, i64)> = current
        .by_value
        .into_iter()
        .map(|(value, sum)| {
            let before = baseline.by_value.remove(&value).map_or(0, |b| b.total);
            (value, sum, before)
        })
        .collect();
    groups.extend(
        baseline
            .by_value
            .drain()
            .map(|(value, sum)| (value, GroupSum::default(), sum.total)),
    );

    type Order<'a> = (Reverse<i64>, Reverse<i64>, &'a str);
    fn order(group: &(String, GroupSum, i64)) -> Order<'_> {
        (Reverse(group.1.total), Reverse(group.2), &group.0)
    }
    // The cut ranks by the larger side, so a group only the baseline
    // holds is not lost to it.
    groups.sort_unstable_by(|a, b| {
        let weight = |g: &(String, GroupSum, i64)| Reverse(g.1.total.max(g.2));
        (weight(a), order(a)).cmp(&(weight(b), order(b)))
    });
    let dropped = groups.split_off(max_groups.min(groups.len()));
    groups.sort_unstable_by(|a, b| order(a).cmp(&order(b)));

    let mut other = current.untracked;
    let mut other_before = baseline.untracked.total;
    for (_, sum, before) in &dropped {
        other.add(sum);
        other_before = other_before.saturating_add(*before);
    }
    other.timeline.resize(buckets, 0);

    let mut out = Breakdown {
        values: Vec::with_capacity(groups.len()),
        total: Vec::with_capacity(groups.len()),
        rows: Vec::with_capacity(groups.len()),
        series: Vec::with_capacity(groups.len()),
        baseline_total: with_baseline.then(Vec::new),
        other: OtherGroups {
            total: other.total,
            rows: other.rows,
            series: other.timeline,
            count: dropped.len() as u64,
            baseline_total: with_baseline.then_some(other_before),
        },
        truncated,
    };
    for (value, mut sum, before) in groups {
        sum.timeline.resize(buckets, 0);
        out.values.push(value);
        out.total.push(sum.total);
        out.rows.push(sum.rows);
        out.series.push(sum.timeline);
        if let Some(column) = &mut out.baseline_total {
            column.push(before);
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn groups(of: &[(&str, i64, u64, &[i64])]) -> Groups {
        Groups {
            by_value: of
                .iter()
                .map(|&(value, total, rows, timeline)| {
                    let sum = GroupSum {
                        total,
                        rows,
                        timeline: timeline.to_vec(),
                    };
                    (value.to_string(), sum)
                })
                .collect(),
            ..Groups::default()
        }
    }

    #[test]
    fn the_largest_groups_are_listed_and_the_rest_is_other() {
        let current = groups(&[
            ("b", 5, 2, &[5, 0]),
            ("a", 5, 1, &[0, 5]),
            ("", 9, 3, &[4, 5]),
            ("c", 1, 1, &[1, 0]),
            ("d", 2, 1, &[0, 2]),
        ]);
        let all = breakdown(current.clone(), None, 10, 2);
        // By total, then by value; the empty value is a group like any
        // other.
        assert_eq!(all.values, vec!["", "a", "b", "d", "c"]);
        assert_eq!(all.total, vec![9, 5, 5, 2, 1]);
        assert_eq!(all.rows, vec![3, 1, 2, 1, 1]);
        assert_eq!(all.series[1], vec![0, 5]);
        assert_eq!(all.baseline_total, None);
        assert_eq!(
            all.other,
            OtherGroups {
                total: 0,
                rows: 0,
                series: vec![0, 0],
                count: 0,
                baseline_total: None,
            }
        );
        assert!(!all.truncated);

        let cut = breakdown(current, None, 2, 2);
        assert_eq!(cut.values, vec!["", "a"]);
        assert_eq!(
            cut.other,
            OtherGroups {
                total: 8,
                rows: 4,
                series: vec![6, 2],
                count: 3,
                baseline_total: None,
            }
        );
    }

    #[test]
    fn a_baseline_gives_every_group_its_total_and_the_cut_ranks_by_the_larger_side() {
        let current = groups(&[("a", 7, 1, &[7]), ("b", 3, 1, &[3]), ("c", 1, 1, &[1])]);
        let baseline = groups(&[("a", 4, 1, &[4]), ("gone", 9, 2, &[9]), ("c", 2, 1, &[2])]);
        let all = breakdown(current.clone(), Some(baseline.clone()), 10, 1);
        assert_eq!(all.values, vec!["a", "b", "c", "gone"]);
        assert_eq!(all.total, vec![7, 3, 1, 0]);
        assert_eq!(all.baseline_total, Some(vec![4, 0, 2, 9]));
        assert_eq!(all.series[3], vec![0]);
        assert_eq!(all.other.baseline_total, Some(0));

        // Two places: `gone` outranks `b` by its baseline total, and the
        // output is still ordered by the current total.
        let cut = breakdown(current, Some(baseline), 2, 1);
        assert_eq!(cut.values, vec!["a", "gone"]);
        assert_eq!(cut.baseline_total, Some(vec![4, 9]));
        assert_eq!(
            cut.other,
            OtherGroups {
                total: 4,
                rows: 2,
                series: vec![4],
                count: 2,
                baseline_total: Some(2),
            }
        );
    }

    #[test]
    fn untracked_rows_are_in_other_and_set_truncated() {
        let mut current = groups(&[("a", 7, 1, &[7, 0])]);
        current.untracked = GroupSum {
            total: 5,
            rows: 2,
            timeline: vec![2, 3],
        };
        current.truncated = true;
        let mut baseline = groups(&[("a", 1, 1, &[])]);
        baseline.untracked.total = 6;
        let out = breakdown(current, Some(baseline), 10, 2);
        assert_eq!(out.values, vec!["a"]);
        assert_eq!(
            out.other,
            OtherGroups {
                total: 5,
                rows: 2,
                series: vec![2, 3],
                // Nothing holds the untracked values to count them.
                count: 0,
                baseline_total: Some(6),
            }
        );
        assert!(out.truncated);
    }

    #[test]
    fn no_groups_is_an_empty_breakdown_with_a_zero_other() {
        let out = breakdown(Groups::default(), None, 10, 3);
        assert!(out.values.is_empty() && out.series.is_empty());
        assert_eq!(out.other.series, vec![0, 0, 0]);
        assert_eq!((out.other.total, out.other.count), (0, 0));
    }
}
