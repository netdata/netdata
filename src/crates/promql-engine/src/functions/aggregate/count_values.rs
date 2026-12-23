// SPDX-License-Identifier: GPL-3.0-or-later
// Value-dependent grouping follows pinned promql/engine.go; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    frontend::{
        ast::{Expr, NodeId, ParsedExpression},
        token::TokenKind,
    },
    functions::label_functions,
    model::label_hash,
    model::label_sets,
    model::result::{OwnedLabels, OwnedValue, append_bytes_checked},
    plan::preparation::Prepared,
    plan::rules::{EvaluatedSample, EvaluationError, EvaluationOptions},
    support::heap_sort,
    support::position_index::PositionIndex,
};
use std::cell::RefCell;

const LINEAR_ENTRIES: usize = 8;

pub(crate) fn is_count(expression: &Expr) -> bool {
    matches!(
        expression,
        Expr::Aggregate {
            operator: TokenKind::COUNT_VALUES,
            ..
        }
    )
}
struct Binding {
    labels: OwnedLabels,
}
pub(crate) struct Plan {
    destination: Vec<u8>,
    grouping: Vec<Vec<u8>>,
    without: bool,
}
impl Plan {
    pub(crate) fn prepare(
        expression: &ParsedExpression,
        node: NodeId,
        prepared: &Prepared,
        account: &QueryAccounting,
    ) -> Result<Self, EvaluationError> {
        let Expr::Aggregate {
            parameter: Some(parameter),
            grouping,
            without,
            ..
        } = &expression.arena[node].expression
        else {
            unreachable!("typed count_values parameter")
        };
        account.work(1);
        let parameter = prepared
            .preprocessing
            .child(expression, node, *parameter, account);
        let Expr::String(name) = &expression.arena[parameter].expression else {
            assert!(matches!(
                expression.arena[parameter].expression,
                Expr::Paren(_)
            ));
            return Err(label_functions::string_literal_error(account));
        };
        if !label_functions::valid_name(name, account) {
            let mut message = Vec::new();
            append_bytes_checked(&mut message, b"invalid label name ", account);
            label_sets::quoted(&mut message, name, account);
            return Err(EvaluationError::Runtime(message));
        }
        let mut destination = Vec::new();
        append_bytes_checked(&mut destination, name, account);
        let mut names = Vec::new();
        for name in grouping.as_deref().unwrap_or(&[]) {
            let mut copy = Vec::new();
            append_bytes_checked(&mut copy, name, account);
            names.push(copy);
        }
        if !without {
            let mut copy = Vec::new();
            append_bytes_checked(&mut copy, &destination, account);
            names.push(copy);
        }
        heap_sort::sort(&mut names, account, |left, right| {
            label_sets::compare(left, right, account)
        });
        Ok(Self {
            destination,
            grouping: names,
            without: *without,
        })
    }
    fn hash(&self, labels: &OwnedLabels, account: &QueryAccounting) -> u64 {
        if !self.without && self.grouping.is_empty() {
            0
        } else {
            label_hash::grouping(labels, account)
        }
    }
}

pub(crate) struct Cache {
    entries: Vec<Binding>,
    lookup: Option<Box<PositionIndex>>,
}
impl Cache {
    pub(crate) fn new() -> Self {
        Self {
            entries: Vec::new(),
            lookup: None,
        }
    }
    pub(crate) fn binding_labels(&self, ordinal: usize) -> Option<&OwnedLabels> {
        self.entries.get(ordinal).map(|entry| &entry.labels)
    }

    pub(crate) fn binding_count(&self) -> usize {
        self.entries.len()
    }

    fn find(&self, hash: u64, labels: &OwnedLabels, account: &QueryAccounting) -> Option<usize> {
        if let Some(lookup) = &self.lookup {
            return lookup.find(
                hash,
                |prior| label_sets::same(&self.entries[prior].labels, labels, account),
                account,
            );
        }
        for (ordinal, candidate) in self.entries.iter().enumerate() {
            account.work(1);
            if label_sets::same(&candidate.labels, labels, account) {
                return Some(ordinal);
            }
        }
        None
    }
    fn insert(
        &mut self,
        hash: u64,
        labels: &OwnedLabels,
        plan: &Plan,
        account: &QueryAccounting,
    ) -> usize {
        let labels = labels.copy_checked(account);
        let ordinal = self.entries.len();
        let binding = Binding { labels };
        if ordinal < LINEAR_ENTRIES {
            self.entries.push(binding);
            return ordinal;
        }
        self.entries.reserve(1);
        insert_position(
            &mut self.lookup,
            hash,
            ordinal,
            |prior| plan.hash(&self.entries[prior].labels, account),
            account,
        );
        // The index and reserved vector become visible together, before another fallible check.
        self.entries.push(binding);
        ordinal
    }
}
#[derive(Clone, Copy)]
pub(crate) struct Preparation<'a> {
    pub(crate) cache: &'a RefCell<Cache>,
}

struct Group {
    hash: u64,
    full_hash: u64,
    labels: OwnedLabels,
    count: i64,
    ordinal: usize,
}
pub(crate) struct Step<'a> {
    plan: &'a Plan,
    groups: Vec<Group>,
    lookup: Option<Box<PositionIndex>>,
    position: usize,
}
impl<'a> Step<'a> {
    pub(crate) fn new(plan: &'a Plan) -> Self {
        Self {
            plan,
            groups: Vec::new(),
            lookup: None,
            position: 0,
        }
    }
    pub(crate) fn receive(
        &mut self,
        sample: EvaluatedSample<'_>,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let mut value = Vec::new();
        match &sample.value {
            OwnedValue::Float(value_float) => {
                go_std::strconv::append_fixed(&mut value, *value_float)
            }
            OwnedValue::Histogram(histogram) => {
                crate::histogram::text::append(&mut value, histogram.as_ref(), account)?
            }
        }
        let labels = self.group_labels(&sample.labels, &value, account)?;
        let hash = self.plan.hash(&labels, account);
        if let Some(lookup) = &self.lookup {
            if let Some(position) =
                lookup.find(hash, |prior| self.groups[prior].hash == hash, account)
            {
                self.groups[position].count = self.groups[position].count.wrapping_add(1);
                return Ok(());
            }
        } else {
            for group in &mut *self.groups {
                account.work(1);
                if group.hash == hash {
                    group.count = group.count.wrapping_add(1);
                    return Ok(());
                }
            }
        }
        let group = Group {
            hash,
            full_hash: 0,
            labels,
            count: 1,
            ordinal: self.groups.len(),
        };
        if self.groups.len() < LINEAR_ENTRIES {
            self.groups.push(group);
            return Ok(());
        }
        self.groups.reserve(1);
        insert_position(
            &mut self.lookup,
            hash,
            self.groups.len(),
            |prior| self.groups[prior].hash,
            account,
        );
        self.groups.push(group);
        Ok(())
    }
    fn group_labels(
        &self,
        source: &OwnedLabels,
        value: &[u8],
        account: &QueryAccounting,
    ) -> Result<OwnedLabels, EvaluationError> {
        let destination = &self.plan.destination;
        let mut inserted = false;
        // Validate the virtual replacement before discarding any field through grouping.
        for label in &*source.0 {
            account.work(1);
            let order = label_sets::compare(destination, &label.name, account);
            if !inserted && !order.is_gt() {
                crate::model::label_encoding::field(destination, account)?;
                crate::model::label_encoding::field(value, account)?;
                inserted = true;
            }
            if !order.is_eq() {
                crate::model::label_encoding::field(&label.name, account)?;
                crate::model::label_encoding::field(&label.value, account)?;
            }
        }
        if !inserted {
            crate::model::label_encoding::field(destination, account)?;
            crate::model::label_encoding::field(value, account)?;
        }
        let mut labels = source.copy_filtered_checked(account, |label| {
            if label_sets::equal(&label.name, destination, account) {
                return false;
            }
            label_sets::keep_name(
                &label.name,
                Some(&self.plan.grouping),
                self.plan.without,
                account,
            )
        });
        if label_sets::keep_name(
            destination,
            Some(&self.plan.grouping),
            self.plan.without,
            account,
        ) {
            labels.set(destination, value, account);
        }
        Ok(labels)
    }
    pub(crate) fn finish_in_order(
        &mut self,
        options: EvaluationOptions,
        preparation: Preparation<'_>,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        // Finish reorders groups; their collection positions must not survive that boundary.
        self.lookup = None;
        if !options.delayed_name_removal || options.start_ms != options.end_ms {
            for group in &mut *self.groups {
                group.full_hash = label_hash::full(&group.labels, account)?;
            }
            heap_sort::sort(&mut self.groups, account, |left, right| {
                left.full_hash.cmp(&right.full_hash)
            });
            for pair in self.groups.windows(2) {
                account.work(1);
                if pair[0].full_hash == pair[1].full_hash {
                    return Err(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset",
                    ));
                }
            }
        }
        if !options.delayed_name_removal || options.start_ms != options.end_ms {
            heap_sort::sort(&mut self.groups, account, |a, b| a.ordinal.cmp(&b.ordinal));
        }
        for group in &mut *self.groups {
            let mut cache = preparation.cache.borrow_mut();
            group.ordinal = match cache.find(group.hash, &group.labels, account) {
                Some(ordinal) => ordinal,
                None => cache.insert(group.hash, &group.labels, self.plan, account),
            };
        }
        Ok(())
    }
    pub(crate) fn next(
        &mut self,
        time_ms: i64,
        account: &QueryAccounting,
    ) -> Option<EvaluatedSample<'a>> {
        let group = self.groups.get_mut(self.position)?;
        self.position += 1;
        Some(EvaluatedSample {
            ordinal: group.ordinal,
            labels: std::mem::replace(&mut group.labels, OwnedLabels::new()).into(),
            float_samples: Some(crate::base::statistics::OwnedSamples::new(account, 1)),
            value: OwnedValue::Float(group.count as f64),
            source_time_ms: time_ms,
            source_start_time_ms: 0,
            drop_name: false,
        })
    }
}

fn insert_position(
    lookup: &mut Option<Box<PositionIndex>>,
    hash: u64,
    position: usize,
    mut hash_of: impl FnMut(usize) -> u64,
    account: &QueryAccounting,
) {
    if let Some(lookup) = lookup {
        lookup.insert_new(hash, position, hash_of, account);
    } else if position == LINEAR_ENTRIES {
        // Tiny owners retain their original scan; publish the complete index only after growth.
        let mut index = PositionIndex::new();
        for prior in 0..position {
            account.work(1);
            let prior_hash = hash_of(prior);
            index.insert_new(prior_hash, prior, &mut hash_of, account);
        }
        index.insert_new(hash, position, hash_of, account);
        *lookup = Some(Box::new(index));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    use crate::{
        base::accounting::EngineAccounting, histogram::work::HistogramWork,
        testing::test_storage::group_preparation,
    };

    fn plan() -> Plan {
        let destination = b"v".to_vec();
        let mut grouping = Vec::new();
        for name in [b"id".as_slice(), b"v"] {
            let value = name.to_vec();
            grouping.push(value);
        }
        Plan {
            destination,
            grouping,
            without: true,
        }
    }

    fn labels(fields: &[(&[u8], &[u8])]) -> OwnedLabels {
        let mut result = OwnedLabels::new();
        for (name, value) in fields {
            result.push(name, value);
        }
        result
    }

    fn sample(labels: OwnedLabels, value: OwnedValue) -> EvaluatedSample<'static> {
        EvaluatedSample {
            ordinal: 0,
            labels: labels.into(),
            value,
            float_samples: None,
            source_time_ms: 0,
            source_start_time_ms: 0,
            drop_name: false,
        }
    }

    fn options() -> EvaluationOptions {
        EvaluationOptions {
            time_ms: 0,
            start_ms: 0,
            end_ms: 1000,
            step_ms: 1000,
            lookback_ms: 1,
            delayed_name_removal: false,
        }
    }

    #[test]
    fn count_values_lookup_keeps_group_collisions_and_transfers_exact_bindings() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let plan = plan();
        let cache = RefCell::new(Cache::new());
        let first = labels(&[(b"a", b"b\xffx\xffy")]);
        let second = labels(&[(b"a", b"b"), (b"x", b"y")]);
        let hash = plan.hash(&first, &account);
        assert_eq!(hash, plan.hash(&second, &account));
        let mut step = Step::new(&plan);
        for index in 0..16 {
            step.receive(
                sample(
                    labels(&[(b"a", index.to_string().as_bytes())]),
                    OwnedValue::Float(7.0),
                ),
                &account,
            )
            .unwrap();
        }
        for key in [&first, &second] {
            step.receive(
                sample(key.copy_checked(&account), OwnedValue::Float(7.0)),
                &account,
            )
            .unwrap();
        }
        assert!(step.lookup.is_some());
        assert_eq!(step.groups.len(), 17);
        let collided = step.groups.iter().find(|group| group.hash == hash).unwrap();
        assert_eq!(collided.count, 2);
        assert!(label_sets::same(&collided.labels, &first, &account));
        step.finish_in_order(options(), Preparation { cache: &cache }, &account)
            .unwrap();
        assert!(step.lookup.is_none());
        drop(step);
        let mut step = Step::new(&plan);
        step.receive(
            sample(second.copy_checked(&account), OwnedValue::Float(7.0)),
            &account,
        )
        .unwrap();
        step.finish_in_order(options(), Preparation { cache: &cache }, &account)
            .unwrap();
        drop(step);
        let mut cache = cache.into_inner();
        assert_eq!(cache.entries.len(), 18);
        for key in [labels(&[]), labels(&[(b"a", b"new")])] {
            let hash = plan.hash(&key, &account);
            assert_eq!(cache.find(hash, &key, &account), None);
            cache.insert(hash, &key, &plan, &account);
        }
    }

    #[test]
    fn count_values_lookup_hits_preserve_late_validation_errors() {
        use crate::{histogram::FloatHistogram, model::value::SampleValueRef};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let plan = plan();
        let mut step = Step::new(&plan);
        for index in 0..9 {
            let key = index.to_string();
            step.receive(
                sample(labels(&[(b"a", key.as_bytes())]), OwnedValue::Float(7.0)),
                &account,
            )
            .unwrap();
        }
        assert!(step.lookup.is_some());
        let histogram = FloatHistogram {
            schema: crate::histogram::CUSTOM_BUCKETS_SCHEMA,
            zero_count: 1.0,
            ..FloatHistogram::default()
        };
        let value = OwnedValue::from_sample_with(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            HistogramWork::new(&account),
        );
        let crate::model::value::SampleValueRef::FloatHistogram(raw) = value.as_ref() else {
            panic!("raw float histogram")
        };
        assert_eq!(raw.zero_count, 1.0);
        let error = step
            .receive(sample(labels(&[(b"a", b"0")]), value), &account)
            .unwrap_err();
        let EvaluationError::Storage(crate::storage::StorageError::Runtime {
            wrapped: false,
            message,
        }) = error
        else {
            panic!("native source error")
        };
        assert_eq!(
            &*message,
            b"histograms with custom buckets have no zero bucket"
        );
        let oversized = vec![b'x'; crate::model::label_encoding::FIELD_BOUNDARY];
        let error = step
            .receive(
                sample(
                    labels(&[(b"a", b"0"), (b"id", &oversized)]),
                    OwnedValue::Float(7.0),
                ),
                &account,
            )
            .unwrap_err();
        let EvaluationError::Runtime(message) = error else {
            panic!("field boundary error")
        };
        assert_eq!(&*message, crate::model::label_encoding::TOO_LONG.as_bytes());
        assert_eq!(step.groups.len(), 9);
        assert!(step.groups.iter().all(|group| group.count == 1));
    }
    #[test]
    fn count_values_keeps_the_grouping_label_and_drops_a_large_payload() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut plan = plan();
        plan.without = false;
        let padding = vec![b'p'; 16 * 1024];
        let source = labels(&[
            (b"__name__", b"m"),
            (b"id", b"0"),
            (b"padding", &padding),
            (b"v", b"old"),
        ]);
        let original = group_preparation::raw(&source);
        let cache = RefCell::new(Cache::new());
        let mut step = Step::new(&plan);
        for _ in 0..2 {
            step.receive(
                EvaluatedSample {
                    ordinal: 0,
                    labels: crate::model::sample_labels::SampleLabels::Borrowed(&source),
                    value: OwnedValue::Float(7.0),
                    float_samples: None,
                    source_time_ms: 1000,
                    source_start_time_ms: 0,
                    drop_name: false,
                },
                &account,
            )
            .unwrap();
            assert_eq!(group_preparation::raw(&source), original);
        }
        step.finish_in_order(options(), Preparation { cache: &cache }, &account)
            .unwrap();
        let result = step.next(1000, &account).unwrap();
        assert_eq!(result.ordinal, 0);
        assert_eq!(result.source_time_ms, 1000);
        assert_eq!(result.source_start_time_ms, 0);
        assert!(!result.drop_name);
        let OwnedValue::Float(value) = result.value else {
            panic!("count result")
        };
        assert_eq!(value.to_bits(), 2.0_f64.to_bits());
        assert_eq!(
            group_preparation::raw(&result.labels),
            vec![
                (b"id".to_vec(), b"0".to_vec()),
                (b"v".to_vec(), b"7".to_vec())
            ],
        );
        assert!(step.next(1000, &account).is_none());
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 1);
    }

    fn borrowed_sample(labels: &OwnedLabels, value: OwnedValue) -> EvaluatedSample<'_> {
        EvaluatedSample {
            ordinal: 0,
            labels: crate::model::sample_labels::SampleLabels::Borrowed(labels),
            value,
            float_samples: None,
            source_time_ms: 0,
            source_start_time_ms: 0,
            drop_name: false,
        }
    }

    #[test]
    fn count_values_groups_by_the_replaced_label_set() {
        use std::collections::BTreeMap;
        let inputs: &[&[(&[u8], &[u8])]] = &[
            &[],
            &[
                (b"__name__", b"m"),
                (b"id", b"x"),
                (b"v", b"old"),
                (b"zz", b"last"),
            ],
            &[(b"a", b"first"), (b"id", b"x"), (b"zz", b"last")],
            &[(b"", b"raw"), (b"id", &[0, 255]), (b"v", b"old")],
        ];
        let engine = EngineAccounting::default();
        let account = engine.query();
        for without in [false, true] {
            for destination in [b"0".as_slice(), b"v", b"zz", b"__name__"] {
                for fields in inputs {
                    let mut plan = plan();
                    plan.without = without;
                    plan.destination.clear();
                    plan.destination.extend_from_slice(destination);
                    plan.grouping.clear();
                    for name in [b"id".as_slice(), destination, destination] {
                        let copy = name.to_vec();
                        plan.grouping.push(copy);
                    }
                    let source = labels(fields);
                    let original = group_preparation::raw(&source);
                    let mut step = Step::new(&plan);
                    for _ in 0..2 {
                        step.receive(borrowed_sample(&source, OwnedValue::Float(-0.0)), &account)
                            .unwrap();
                    }
                    let mut expected: BTreeMap<&[u8], &[u8]> = fields.iter().copied().collect();
                    expected.insert(destination, b"-0");
                    expected.retain(|name, _| {
                        let named = *name == b"id" || *name == destination;
                        if without {
                            !named && *name != b"__name__"
                        } else {
                            named
                        }
                    });
                    let expected: Vec<_> = expected
                        .into_iter()
                        .map(|(name, value)| (name.to_vec(), value.to_vec()))
                        .collect();
                    assert_eq!(step.groups.len(), 1);
                    assert_eq!(step.groups[0].count, 2);
                    assert_eq!(group_preparation::raw(&step.groups[0].labels), expected);
                    assert_eq!(group_preparation::raw(&source), original);
                }
            }
        }
        // Group hashes deliberately merge these raw byte aliases,while bindings remain exact.
        let engine = EngineAccounting::default();
        let account = engine.query();
        let plan = plan();
        let first = labels(&[(b"a", b"b\xffx\xffy")]);
        let second = labels(&[(b"a", b"b"), (b"x", b"y")]);
        let mut step = Step::new(&plan);
        for source in [&first, &second] {
            step.receive(borrowed_sample(source, OwnedValue::Float(7.0)), &account)
                .unwrap();
        }
        assert_eq!(step.groups.len(), 1);
        assert_eq!(step.groups[0].count, 2);
        assert_eq!(
            group_preparation::raw(&step.groups[0].labels),
            group_preparation::raw(&first)
        );
    }

    #[test]
    fn count_values_borrowed_preserves_full_validation_and_overwrite_errors() {
        use crate::{histogram::FloatHistogram, model::value::SampleValueRef};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut plan = plan();
        plan.without = false;
        let mut step = Step::new(&plan);
        for index in 0..9 {
            let id = index.to_string();
            let source = labels(&[(b"id", id.as_bytes())]);
            step.receive(borrowed_sample(&source, OwnedValue::Float(7.0)), &account)
                .unwrap();
        }
        assert!(step.lookup.is_some());
        let oversized = vec![b'x'; crate::model::label_encoding::FIELD_BOUNDARY];
        let source = labels(&[(b"id", b"0"), (b"padding", &oversized)]);
        let original = group_preparation::raw(&source);
        let histogram = FloatHistogram {
            schema: crate::histogram::CUSTOM_BUCKETS_SCHEMA,
            zero_count: 1.0,
            ..FloatHistogram::default()
        };
        let value = OwnedValue::from_sample_with(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            HistogramWork::new(&account),
        );
        let error = step
            .receive(borrowed_sample(&source, value), &account)
            .unwrap_err();
        let EvaluationError::Storage(crate::storage::StorageError::Runtime {
            wrapped: false,
            message,
        }) = error
        else {
            panic!("native formatting must precede discarded field encoding")
        };
        assert_eq!(
            &*message,
            b"histograms with custom buckets have no zero bucket"
        );
        let error = step
            .receive(borrowed_sample(&source, OwnedValue::Float(7.0)), &account)
            .unwrap_err();
        let EvaluationError::Runtime(message) = error else {
            panic!("discarded field still validates")
        };
        assert_eq!(&*message, crate::model::label_encoding::TOO_LONG.as_bytes());
        assert_eq!(group_preparation::raw(&source), original);
        assert_eq!(step.groups.len(), 9);
        assert!(step.groups.iter().all(|group| group.count == 1));
        let source = labels(&[(b"id", b"0"), (b"v", &oversized)]);
        step.receive(borrowed_sample(&source, OwnedValue::Float(7.0)), &account)
            .unwrap();
        assert_eq!(step.groups.len(), 9);
        assert_eq!(
            step.groups
                .iter()
                .find(|group| group
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"id" && &*label.value == b"0"))
                .unwrap()
                .count,
            2
        );
        // Removing the destination through without must not suppress its formatter error.
        drop(step);
        plan.without = true;
        let mut step = Step::new(&plan);
        let source = labels(&[(b"id", b"0")]);
        let value = OwnedValue::from_sample_with(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            HistogramWork::new(&account),
        );
        assert!(matches!(
            step.receive(borrowed_sample(&source, value), &account),
            Err(EvaluationError::Storage(
                crate::storage::StorageError::Runtime { wrapped: false, .. }
            ))
        ));
        assert!(step.groups.is_empty());
    }
}
