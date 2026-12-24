// SPDX-License-Identifier: GPL-3.0-or-later
// The ranks follow pinned promql/engine.go and quantile.go; see NOTICE.
use crate::{
    base::{
        accounting::QueryAccounting,
        statistics::{OwnedSamples, weight},
    },
    frontend::ast::{Expr, NodeId, ParsedExpression},
    functions::aggregate::StepGroups,
    model::annotations::AnnotationKind,
    model::result::OwnedValue,
    model::sample_labels::SampleLabels,
    model::value::SampleValueRef,
    plan::descriptors::{Descriptor, GroupDescriptor, PreparedGroupKey},
    plan::rules::EvaluatedSample,
    support::position_index::PositionIndex,
};
use go_std::math::{floor, source_add, source_mul};
use go_std::sort::sort_by_with;
use std::cmp::Ordering;

const NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);

pub(crate) struct Plan {
    /// By input: its group, or `usize::MAX` if it never has a sample.
    bindings: Vec<usize>,
    index: PositionIndex,
}

impl Plan {
    pub(crate) fn new() -> Self {
        Self {
            bindings: Vec::new(),
            index: PositionIndex::new(),
        }
    }

    pub(crate) fn input_group(&self, ordinal: usize) -> usize {
        self.bindings[ordinal]
    }

    fn append_rows(
        &mut self,
        rows: Vec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        groups: &mut Vec<GroupDescriptor>,
        account: &QueryAccounting,
    ) {
        let Expr::Aggregate {
            grouping, without, ..
        } = &expression.arena[node].expression
        else {
            unreachable!("typed quantile aggregate")
        };
        for row in rows {
            account.work(1);
            if !row.available() {
                self.bindings.push(usize::MAX);
                continue;
            }
            // The empty index cannot contain a hit, so its first key must be retained.
            let key = if groups.is_empty() {
                PreparedGroupKey::copied(&row.labels, grouping.as_deref(), *without, account)
            } else {
                PreparedGroupKey::new(&row.labels, grouping.as_deref(), *without, account)
            };
            let hash = key.hash();
            let position = if let Some(position) =
                self.index
                    .find(hash, |position| groups[position].hash == hash, account)
            {
                position
            } else {
                let position = groups.len();
                groups.push(GroupDescriptor {
                    hash,
                    labels: key.into_owned(account),
                });
                self.index
                    .insert_new(hash, position, |prior| groups[prior].hash, account);
                position
            };
            self.bindings.push(position);
        }
    }

    fn clear_prepared(&mut self) {
        self.bindings = Vec::new();
        self.index = PositionIndex::new();
    }

    pub(crate) fn prepare_rows(
        &mut self,
        rows: Vec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        account: &QueryAccounting,
    ) -> Vec<GroupDescriptor> {
        self.clear_prepared();
        let mut groups = Vec::<GroupDescriptor>::new();
        self.append_rows(rows, expression, node, &mut groups, account);
        groups
    }

    pub(crate) fn append_current_rows(
        &mut self,
        rows: Vec<Descriptor>,
        expression: &ParsedExpression,
        node: NodeId,
        groups: &mut Vec<GroupDescriptor>,
        account: &QueryAccounting,
    ) {
        self.append_rows(rows, expression, node, groups, account)
    }
}

/// One input of a step.
pub(crate) struct Input<'v> {
    pub(crate) ordinal: usize,
    pub(crate) value: SampleValueRef<'v>,
    pub(crate) drop_name: bool,
}

struct Group {
    values: Vec<f64>,
    drop_name: bool,
}

impl Plan {
    /// Gives `emit` the quantile of each group with a number, and returns the note of the step. The groups come in
    /// the order of their first inputs if `follow_presence`, as a one-step evaluation must publish them.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn evaluate<'a, 'v>(
        &self,
        descriptors: &'a [GroupDescriptor],
        parameter: f64,
        time_ms: i64,
        follow_presence: bool,
        inputs: impl Iterator<Item = Input<'v>>,
        account: &QueryAccounting,
        mut emit: impl FnMut(EvaluatedSample<'a>),
    ) -> Option<AnnotationKind> {
        // Held for its count: the parameter is one sample of the step.
        let _parameter = OwnedSamples::new(account, 1);
        let mut groups = StepGroups::new();
        let mut ignored = false;
        for input in inputs {
            account.work(1);
            let binding = self.bindings[input.ordinal];
            if binding == usize::MAX {
                continue;
            }
            let place = groups.reach(binding, || Group {
                values: Vec::new(),
                drop_name: false,
            });
            let group = &mut groups[place];
            // The flags of histograms count only from the first number on.
            group.drop_name = input.drop_name || (group.drop_name && !group.values.is_empty());
            if let SampleValueRef::Float(value) = input.value {
                group.values.push(value);
            } else {
                // Held for its count: the histogram that is read.
                let _histogram = OwnedSamples::new(account, weight(input.value));
                ignored = true;
            }
        }
        for (ordinal, mut group) in groups.finish(follow_presence, account) {
            if group.values.is_empty() {
                continue;
            }
            let value = quantile(parameter, &mut group.values, account);
            emit(EvaluatedSample {
                ordinal,
                labels: SampleLabels::Borrowed(&descriptors[ordinal].labels),
                float_samples: Some(OwnedSamples::new(account, 1)),
                value: OwnedValue::Float(value),
                source_time_ms: time_ms,
                source_start_time_ms: 0,
                drop_name: group.drop_name,
            });
        }
        ignored.then_some(AnnotationKind::HistogramIgnoredInAggregation(
            crate::frontend::token::TokenKind::QUANTILE,
        ))
    }
}

fn quantile(parameter: f64, values: &mut [f64], account: &QueryAccounting) -> f64 {
    if parameter.is_nan() {
        return NAN;
    }
    if parameter < 0.0 {
        return f64::NEG_INFINITY;
    }
    if parameter > 1.0 {
        return f64::INFINITY;
    }
    // Go's swaps decide which of the equal numbers, such as +0 and -0 or two NaNs, stands at a rank.
    let less = |left: &f64, right: &f64| match left.is_nan() || left < right {
        true => Ordering::Less,
        false => Ordering::Equal,
    };
    let mut steps = 0;
    sort_by_with(values, less, || steps += 1);
    account.work(steps);
    // Held for their count: the two numbers around the rank.
    let _ends = OwnedSamples::new(account, 2);
    let last = (values.len() - 1) as f64;
    let rank = parameter * last;
    let lower = floor(rank).max(0.0);
    let upper = (lower + 1.0).min(last);
    let weight = rank - floor(rank);
    let lower = source_mul(1.0 - weight, values[lower as usize]);
    let upper = source_mul(values[upper as usize], weight);
    source_add(upper, lower)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::storage::Control;

    use crate::testing::test_storage::group_preparation as fixture;
    use crate::{base::accounting::QueryAccounting, histogram::FloatHistogram, model::label_hash};

    #[test]
    fn preparation_preserves_the_labels_of_every_group() {
        for count in [1, 32] {
            for unique in [false, true] {
                for fields in [4, 63, 64, 65, 128] {
                    for without in [false, true] {
                        for width in [16, 4096] {
                            let account = QueryAccounting::default();
                            let expression = fixture::expression(
                                &fixture::query("quantile", fields, without),
                                &account,
                            );
                            let rows = fixture::population(count, width, fields, unique, &account);
                            let expected_labels: Vec<_> = rows
                                .iter()
                                .map(|row| vec![(b"job".to_vec(), row.labels.0[2].value.to_vec())])
                                .collect();
                            let mut plan = Plan::new();
                            let groups =
                                plan.prepare_rows(rows, &expression, expression.root, &account);
                            assert_eq!(groups.len(), if unique { count } else { 1 });
                            assert_eq!(
                                &*plan.bindings,
                                (0..count)
                                    .map(|position| if unique { position } else { 0 })
                                    .collect::<Vec<_>>()
                            );
                            for (position, group) in groups.iter().enumerate() {
                                assert_eq!(fixture::raw(&group.labels), expected_labels[position]);
                                assert_eq!(
                                    group.hash,
                                    label_hash::grouping(&group.labels, &account)
                                );
                            }
                        }
                    }
                }
            }
        }
    }

    #[test]
    fn preparation_preserves_first_raw_keys_and_position_bindings() {
        for case in 0..6 {
            for reverse in [false, true] {
                let account = QueryAccounting::default();
                let (rows, expected_groups, bindings, grouping) =
                    fixture::raw_case(case, reverse, &account);
                let expression =
                    fixture::expression(&format!("quantile {grouping}(0.5,m)"), &account);
                let mut plan = Plan::new();
                let groups = plan.prepare_rows(rows, &expression, expression.root, &account);
                assert_eq!(&*plan.bindings, bindings);
                assert_eq!(groups.len(), expected_groups.len());
                for (group, (hash, labels)) in groups.iter().zip(expected_groups) {
                    assert_eq!(group.hash, hash);
                    assert_eq!(fixture::raw(&group.labels), labels);
                }
            }
        }
    }

    #[test]
    fn preparation_preserves_empty_and_only_bit63_keys_across_fallback() {
        for count in [0, 1, 2] {
            for fields in [0, 1, 63, 64, 65, 128] {
                let account = QueryAccounting::default();
                let expression = fixture::expression("quantile by(job)(NaN,m)", &account);
                let raw: fixture::RawLabels = (0..fields)
                    .map(|position| {
                        if position == 63 {
                            (b"job".to_vec(), b"last".to_vec())
                        } else {
                            (format!("f{position:03}").into_bytes(), vec![b'x'])
                        }
                    })
                    .collect();
                let mut raw = vec![raw; count];
                if count == 2 && fields >= 64 {
                    raw[0][63].1 = b"first".to_vec();
                }
                let rows = fixture::rows(raw, &account);
                let mut plan = Plan::new();
                let groups = plan.prepare_rows(rows, &expression, expression.root, &account);
                assert_eq!(plan.bindings.len(), count);
                let distinct = count == 2 && fields >= 64;
                assert_eq!(
                    groups.len(),
                    usize::from(count != 0) + usize::from(distinct)
                );
                if count != 0 {
                    assert_eq!(plan.bindings[0], 0);
                    if count == 2 {
                        assert_eq!(plan.bindings[1], usize::from(distinct));
                    }
                    assert_eq!(
                        fixture::raw(&groups[0].labels),
                        if fields >= 64 {
                            vec![(
                                b"job".to_vec(),
                                if distinct {
                                    b"first".to_vec()
                                } else {
                                    b"last".to_vec()
                                },
                            )]
                        } else {
                            vec![]
                        }
                    );
                    if distinct {
                        assert_eq!(
                            fixture::raw(&groups[1].labels),
                            vec![(b"job".to_vec(), b"last".to_vec())]
                        );
                    }
                }
                for group in &*groups {
                    assert_eq!(group.hash, label_hash::grouping(&group.labels, &account));
                }
            }
        }
        let account = QueryAccounting::default();
        let control = Control::default();
        let expression = fixture::expression("quantile by()(NaN,m)", &account);
        let mut plan = Plan::new();
        control.cancellation.cancel();
        let groups = plan.prepare_rows(Vec::new(), &expression, expression.root, &account);
        assert!(groups.is_empty() && plan.bindings.is_empty());
    }

    fn plan(groups: &[usize]) -> (Plan, Vec<GroupDescriptor>, QueryAccounting) {
        let account = QueryAccounting::default();
        let expression = fixture::expression("quantile by(job)(0.5,m)", &account);
        let rows = groups
            .iter()
            .map(|group| vec![(b"job".to_vec(), group.to_string().into_bytes())])
            .collect();
        let mut plan = Plan::new();
        let rows = fixture::rows(rows, &account);
        let descriptors = plan.prepare_rows(rows, &expression, expression.root, &account);
        (plan, descriptors, QueryAccounting::default())
    }

    fn inputs<'v>(values: &[SampleValueRef<'v>]) -> impl Iterator<Item = Input<'v>> {
        values.iter().enumerate().map(|(ordinal, &value)| Input {
            ordinal,
            value,
            drop_name: false,
        })
    }

    #[test]
    fn a_result_borrows_the_labels_of_its_group_and_keeps_the_flags_of_its_numbers() {
        // One histogram before the numbers and one after them.
        for (flags, expected) in [
            ([false; 4], false),
            ([true, false, false, false], false),
            ([false, true, false, false], true),
            ([false, false, true, false], true),
            ([false, false, false, true], true),
        ] {
            let (plan, descriptors, account) = plan(&[0; 4]);
            let histogram = FloatHistogram::default();
            let histogram = SampleValueRef::FloatHistogram(histogram.as_ref());
            let float = SampleValueRef::Float;
            let values = [histogram, float(1.0), float(2.0), histogram];
            let mut results = Vec::new();
            let note = plan.evaluate(
                &descriptors,
                -1.0,
                3000,
                false,
                inputs(&values).map(|input| Input {
                    drop_name: flags[input.ordinal],
                    ..input
                }),
                &account,
                |sample| results.push(sample),
            );
            assert!(matches!(
                note,
                Some(AnnotationKind::HistogramIgnoredInAggregation(_))
            ));
            let [sample] = &results[..] else {
                panic!("one group has one result")
            };
            assert_eq!((sample.ordinal, sample.drop_name), (0, expected));
            assert_eq!(
                (sample.source_time_ms, sample.source_start_time_ms),
                (3000, 0)
            );
            assert!(matches!(sample.value, OwnedValue::Float(f64::NEG_INFINITY)));
            assert!(matches!(sample.labels, SampleLabels::Borrowed(labels)
                if std::ptr::eq(labels, &descriptors[0].labels)));
            // The parameter and the histogram that is read.
            assert_eq!(
                account.snapshot().statistics.samples.peak_samples,
                1 + weight(histogram)
            );
        }
    }

    #[test]
    fn the_swaps_of_go_choose_among_equal_numbers() {
        let nan = |payload: u64| f64::from_bits(0x7ff8_0000_0000_0000 + payload);
        let pool = [0.0, -0.0, nan(1), nan(2), nan(3), -1.0, 1.0];
        let mut pairs = 0;
        let mut seen = std::collections::HashSet::new();
        for count in [1, 2, 3, 12, 13, 50, 200] {
            for salt in 0..20 {
                let values: Vec<f64> = (0..count)
                    .map(|i| pool[(i * i + salt * 7 + i * salt) % pool.len()])
                    .collect();
                // Go sorts the samples themselves; here their places stand for them.
                let mut places: Vec<usize> = (0..count).collect();
                sort_by_with(
                    &mut places,
                    |&a, &b| match values[a].is_nan() || values[a] < values[b] {
                        true => Ordering::Less,
                        false => Ordering::Equal,
                    },
                    || (),
                );
                let mut sorted = values.clone();
                let value = quantile(0.5, &mut sorted, &QueryAccounting::default());
                // Of two NaNs around the rank, the upper one is the result.
                let ends = [(count - 1) / 2, ((count + 1) / 2).min(count - 1)].map(|at| sorted[at]);
                if ends.iter().all(|end| end.is_nan()) {
                    assert_eq!(value.to_bits(), ends[1].to_bits());
                    pairs += usize::from(ends[0].to_bits() != ends[1].to_bits());
                }
                let expected: Vec<u64> = places.iter().map(|&p| values[p].to_bits()).collect();
                let actual: Vec<u64> = sorted.iter().map(|value| value.to_bits()).collect();
                assert_eq!(actual, expected);
                seen.insert(actual.iter().position(|bits| *bits == 0));
            }
        }
        assert!(seen.len() > 5 && pairs > 5, "{} {pairs}", seen.len());
    }

    #[test]
    fn a_step_reads_each_input_once_and_holds_its_samples() {
        for (parameter, sorts, ends) in [
            (0.9, true, 2),
            (-0.0, true, 2),
            (-1.0, false, 0),
            (f64::NAN, false, 0),
        ] {
            let (plan, descriptors, account) = plan(&(0..900).map(|i| i % 3).collect::<Vec<_>>());
            let values: Vec<_> = (0..900).map(|i| ((i * 7919) % 1000) as f64).collect();
            let mut steps = 0;
            for group in 0..3 {
                let mut values: Vec<_> = values.iter().skip(group).step_by(3).collect();
                sort_by_with(
                    &mut values,
                    |a, b| a.partial_cmp(b).expect("no NaN"),
                    || steps += 1,
                );
            }
            let values: Vec<_> = values.into_iter().map(SampleValueRef::Float).collect();
            let mut results = Vec::new();
            plan.evaluate(
                &descriptors,
                parameter,
                3000,
                false,
                inputs(&values),
                &account,
                |sample| results.push(sample),
            );
            let expected = 900 + if sorts { steps } else { 0 };
            assert_eq!(account.snapshot().work, expected);
            // The parameter, the results before the last one, and what the last one needs.
            assert_eq!(results.len(), 3);
            assert_eq!(
                account.snapshot().statistics.samples.peak_samples,
                (1 + 2 + ends).max(1 + 3)
            );
            assert_eq!(account.current_samples(), 3);
        }
    }
}
