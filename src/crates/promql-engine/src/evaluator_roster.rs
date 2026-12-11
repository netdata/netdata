// SPDX-License-Identifier: GPL-3.0-or-later
//! Whole-query descriptors retain labels and ordinals, never raw sample timelines.
use crate::{
    accounting::{AccountedBox, AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    annotations::AnnotationBuilder,
    evaluator::EvaluationError,
    evaluator_order,
    frontend::ast::{Cardinality, Expr, NodeId, ParsedExpression, VectorMatching},
    label_hash,
    position_index::PositionIndex,
    query_preparation::Prepared,
    result::OwnedLabels,
    storage::{Control, InitialSample, Interrupted, LabelRef},
};

pub(crate) struct GroupDescriptor {
    pub(crate) hash: u64,
    pub(crate) labels: OwnedLabels,
    pub(crate) whole_drop_name: Option<bool>,
}

pub(crate) struct Descriptor {
    pub(crate) labels: OwnedLabels,
    pub(crate) ordinal: usize,
    pub(crate) hash: u64,
    pub(crate) drop_name: bool,
    pub(crate) first_order: usize,
    pub(crate) sources: std::ops::Range<usize>,
    pub(crate) kinds: u8,
    pub(crate) heads: HeadSummary,
}

impl Descriptor {
    // The low two bits are sample kinds. This metadata-only slot can produce neither kind.
    const UNAVAILABLE: u8 = 4;
    pub(crate) fn unavailable(ordinal: usize, account: &QueryAccounting) -> Self {
        Self {
            ordinal,
            labels: OwnedLabels::new(account, MemoryKind::Workspace),
            hash: 0,
            drop_name: false,
            first_order: ordinal,
            sources: 0..0,
            kinds: Self::UNAVAILABLE,
            heads: HeadSummary::default(),
        }
    }

    pub(crate) fn available(&self) -> bool {
        self.kinds != Self::UNAVAILABLE
    }
}

pub(crate) fn has_multiple(
    descriptors: &[Descriptor],
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, Interrupted> {
    has_multiple_observed(descriptors, control, account, |_| {})
}

fn has_multiple_observed(
    descriptors: &[Descriptor],
    control: &Control,
    account: &QueryAccounting,
    mut observe: impl FnMut(&Descriptor),
) -> Result<bool, Interrupted> {
    control.check()?;
    for descriptor in descriptors {
        control.check()?;
        account.work(1);
        observe(descriptor);
        if descriptor.heads.multiple() {
            control.check()?;
            return Ok(true);
        }
    }
    control.check()?;
    Ok(false)
}

#[derive(Clone, Copy, Default)]
pub(crate) struct PointCounts([u8; 2]);
impl PointCounts {
    pub(crate) fn push(&mut self, kind: u8) {
        let index = usize::from(kind == 2);
        self.0[index] = self.0[index].saturating_add(1).min(2);
    }
    fn merge(&mut self, other: Self) {
        for (count, value) in self.0.iter_mut().zip(other.0) {
            *count = count.saturating_add(value).min(2);
        }
    }
    pub(crate) fn repeated(self, kind: u8) -> bool {
        self.0[usize::from(kind == 2)] == 2
    }
}

pub(crate) struct MergeGuard {
    hashes: AccountedVec<u64>,
}
impl MergeGuard {
    pub(crate) fn new(
        mut hashes: AccountedVec<u64>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        evaluator_order::sort(&mut hashes, control, account, u64::cmp)?;
        let (mut position, mut end) = (0, 0);
        while position < hashes.len() {
            let hash = hashes[position];
            let start = position;
            while position < hashes.len() && hashes[position] == hash {
                control.check()?;
                account.work(1);
                position += 1;
            }
            if position - start > 1 {
                hashes[end] = hash;
                end += 1;
            }
        }
        hashes.truncate(end);
        Ok(Self { hashes })
    }
    pub(crate) fn is_empty(&self) -> bool {
        self.hashes.is_empty()
    }
    pub(crate) fn checks(
        &self,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        let (mut left, mut right) = (0, self.hashes.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            match self.hashes[middle].cmp(&hash) {
                std::cmp::Ordering::Less => left = middle + 1,
                std::cmp::Ordering::Greater => right = middle,
                std::cmp::Ordering::Equal => return Ok(true),
            }
        }
        Ok(false)
    }
}

#[derive(Clone, Copy, Default)]
pub(crate) struct HeadSummary {
    times: [i64; 3],
    present: u8,
    sorted: bool,
}
impl HeadSummary {
    fn time(self, index: usize) -> Option<i64> {
        (self.present & (1 << index) != 0).then_some(self.times[index])
    }
    fn record(&mut self, index: usize, time_ms: i64) {
        self.times[index] = self.time(index).map_or(time_ms, |prior| prior.min(time_ms));
        self.present |= 1 << index;
    }
    pub(crate) fn note(&mut self, counts: PointCounts, time_ms: i64) {
        if counts.0[0] == 2 {
            self.record(0, time_ms);
        }
        if counts.0[1] == 2 {
            self.record(1, time_ms);
        }
        if counts.0[0] != 0 && counts.0[1] != 0 {
            self.record(2, time_ms);
        }
    }
    pub(crate) fn merge(&mut self, other: Self) {
        self.sorted |= other.sorted;
        for index in 0..3 {
            if let Some(time_ms) = other.time(index) {
                self.record(index, time_ms);
            }
        }
    }
    pub(crate) fn multiple(self) -> bool {
        self.present != 0
    }
    pub(crate) fn sorted(self) -> bool {
        self.sorted
    }
    pub(crate) fn inherit_order(&mut self, sorted: bool) {
        self.sorted = sorted;
    }
    pub(crate) fn repeated_kind(self) -> bool {
        self.present & 3 != 0
    }
    pub(crate) fn accepts(self, kind: u8, time_ms: i64) -> bool {
        if kind == 1 {
            return self.time(0).is_none_or(|duplicate| time_ms <= duplicate);
        }
        self.time(1).is_none_or(|duplicate| time_ms <= duplicate)
            && self.time(2).is_none_or(|collision| {
                self.time(0).is_some_and(|duplicate| duplicate < collision) || time_ms < collision
            })
    }
}

pub(crate) fn group_key(
    labels: &mut OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), Interrupted> {
    labels.retain_labels_checked(account, control, |label| {
        crate::binary_labels::keep_name(&label.name, grouping, without, control, account)
    })
}

pub(crate) fn copy_group_key(
    labels: &OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<OwnedLabels, Interrupted> {
    let result =
        labels.copy_filtered_checked(account, MemoryKind::Workspace, control, |label| {
            crate::binary_labels::keep_name(&label.name, grouping, without, control, account)
        })?;
    control.check()?;
    Ok(result)
}

pub(crate) fn group_hash(
    labels: &OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, Interrupted> {
    group_hash_with(
        labels.0.iter().map(|label| LabelRef {
            name: &label.name,
            value: &label.value,
        }),
        grouping,
        without,
        control,
        account,
        |_| {},
    )
}

pub(crate) fn group_hash_refs(
    labels: &[LabelRef<'_>],
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, Interrupted> {
    group_hash_with(
        labels.iter().copied(),
        grouping,
        without,
        control,
        account,
        |_| {},
    )
}

pub(crate) struct PreparedGroupKey<'a> {
    hash: u64,
    labels: PreparedGroupLabels<'a>,
}

enum PreparedGroupLabels<'a> {
    Selected { source: &'a OwnedLabels, bits: u64 },
    Copied(OwnedLabels),
}

impl<'a> PreparedGroupKey<'a> {
    pub(crate) fn new(
        source: &'a OwnedLabels,
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        if source.0.len() > u64::BITS as usize {
            // Keep the original walk rather than retaining an unbounded selection map.
            return Self::copied(source, grouping, without, control, account);
        }
        let (mut bits, mut bit) = (0u64, 1u64);
        let hash = group_hash_with(
            source.0.iter().map(|label| LabelRef {
                name: &label.name,
                value: &label.value,
            }),
            grouping,
            without,
            control,
            account,
            |keep| {
                if keep {
                    bits |= bit;
                }
                bit <<= 1;
            },
        )?;
        Ok(Self {
            hash,
            labels: PreparedGroupLabels::Selected { source, bits },
        })
    }

    pub(crate) fn copied(
        source: &'a OwnedLabels,
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        let labels = copy_group_key(source, grouping, without, control, account)?;
        let hash = if !without && grouping.is_none_or(|names| names.is_empty()) {
            0
        } else {
            label_hash::grouping(&labels, control, account)?
        };
        Ok(Self {
            hash,
            labels: PreparedGroupLabels::Copied(labels),
        })
    }

    pub(crate) fn hash(&self) -> u64 {
        self.hash
    }

    pub(crate) fn into_owned(
        self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<OwnedLabels, Interrupted> {
        match self.labels {
            PreparedGroupLabels::Copied(labels) => Ok(labels),
            PreparedGroupLabels::Selected { source, mut bits } => {
                let labels = source.copy_filtered_checked(
                    account,
                    MemoryKind::Workspace,
                    control,
                    |_| {
                        let keep = bits & 1 != 0;
                        bits >>= 1;
                        Ok(keep)
                    },
                )?;
                control.check()?;
                Ok(labels)
            }
        }
    }
}

fn group_hash_with<'a>(
    labels: impl Iterator<Item = LabelRef<'a>>,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
    mut selected: impl FnMut(bool),
) -> Result<u64, Interrupted> {
    control.check()?;
    if !without && grouping.is_none_or(|names| names.is_empty()) {
        return Ok(0);
    }
    label_hash::grouping_filtered(labels, control, account, |label| {
        let keep =
            crate::binary_labels::keep_name(label.name, grouping, without, control, account)?;
        selected(keep);
        Ok(keep)
    })
}

pub(crate) fn group_position<T>(
    groups: &[T],
    hash: u64,
    hash_of: impl Fn(&T) -> u64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<usize>, Interrupted> {
    control.check()?;
    for (index, group) in groups.iter().enumerate() {
        control.check()?;
        account.work(1);
        if hash_of(group) == hash {
            return Ok(Some(index));
        }
    }
    control.check()?;
    Ok(None)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::accounting::EngineAccounting;
    use std::collections::VecDeque;
    #[test]
    fn grouping_keeps_raw_empty_keys_and_first_hash_match() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        for (without, expected) in [
            (false, &[b"a".as_slice(), b"b".as_slice()][..]),
            (true, &[b"c".as_slice()][..]),
        ] {
            let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
            for (name, value) in [
                (b"__name__".as_slice(), b"m".as_slice()),
                (b"a", b""),
                (b"b", b"1"),
                (b"c", b"2"),
            ] {
                labels.push(name, value, &account, MemoryKind::Workspace);
            }
            let names = [b"a", b"b"].map(|name| {
                let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
                owned.extend_from_slice(name);
                owned
            });
            let copied =
                copy_group_key(&labels, Some(&names), without, &control, &account).unwrap();
            group_key(&mut labels, Some(&names), without, &control, &account).unwrap();
            assert_eq!(copied.compare(&labels), std::cmp::Ordering::Equal);
            assert_eq!(
                label_hash::grouping(&copied, &control, &account).unwrap(),
                label_hash::grouping(&labels, &control, &account).unwrap()
            );
            assert_eq!(
                labels
                    .0
                    .iter()
                    .map(|label| &*label.name)
                    .collect::<Vec<_>>(),
                expected
            );
            if !without {
                assert!(labels.0[0].value.is_empty());
                let raw = label_hash::grouping(&labels, &control, &account).unwrap();
                labels.reset_checked(&account, &control).unwrap();
                assert_eq!(labels.0.len(), 1);
                assert_ne!(
                    label_hash::grouping(&labels, &control, &account).unwrap(),
                    raw
                );
            }
        }
        assert_eq!(
            group_position(&[7, 7, 9], 7, |hash| *hash, &control, &account).unwrap(),
            Some(0)
        );
        assert_eq!(
            group_position(&[7, 7, 9], 8, |hash| *hash, &control, &account).unwrap(),
            None
        );
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn copied_group_keys_keep_named_metadata_empty_values_and_source_order() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b""),
            (b"b", b"value"),
        ] {
            source.push(name, value, &account, MemoryKind::Workspace);
        }
        let names = [b"a".as_slice(), b"__name__", b"__type__", b"__unit__"].map(|name| {
            let mut result = AccountedVec::new(&account, MemoryKind::Workspace);
            result.extend_from_slice(name);
            result
        });
        for (grouping, without, expected) in [
            (
                Some(names.as_slice()),
                false,
                vec![b"__name__".as_slice(), b"__type__", b"__unit__", b"a"],
            ),
            (Some(names.as_slice()), true, vec![b"b".as_slice()]),
            (None, false, vec![]),
            (
                None,
                true,
                vec![b"__type__".as_slice(), b"__unit__", b"a", b"b"],
            ),
        ] {
            let copied = copy_group_key(&source, grouping, without, &control, &account).unwrap();
            assert_eq!(
                copied
                    .0
                    .iter()
                    .map(|label| &*label.name)
                    .collect::<Vec<_>>(),
                expected
            );
            if let Some(label) = copied.0.iter().find(|label| &*label.name == b"a") {
                assert!(label.value.is_empty());
            }
            let mut transferred = source
                .copy_checked(&account, MemoryKind::Workspace, &control)
                .unwrap();
            group_key(&mut transferred, grouping, without, &control, &account).unwrap();
            assert_eq!(copied.compare(&transferred), std::cmp::Ordering::Equal);
        }
        assert_eq!(source.0.len(), 5);
        drop((source, names));
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_matches_copied_keys_without_allocating() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b""),
            (b"b", b"kept"),
        ] {
            source.push(name, value, &account, MemoryKind::Workspace);
        }
        source.push(b"z", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
        let groupings: [Option<&[&[u8]]>; 6] = [
            None,
            Some(&[]),
            Some(&[b"missing"]),
            Some(&[b"a", b"a"]),
            Some(&[b"b", b"__name__", b"a", b"__type__", b"__unit__"]),
            Some(&[b"z", b"a", b"z"]),
        ];
        for names in groupings {
            let names: Option<Vec<_>> = names.map(|names| {
                names
                    .iter()
                    .map(|name| {
                        let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
                        owned.extend_from_slice(name);
                        owned
                    })
                    .collect()
            });
            for without in [false, true] {
                let expected = {
                    let copied =
                        copy_group_key(&source, names.as_deref(), without, &control, &account)
                            .unwrap();
                    if !without && names.as_ref().is_none_or(|names| names.is_empty()) {
                        0
                    } else {
                        label_hash::grouping(&copied, &control, &account).unwrap()
                    }
                };
                let refs: Vec<_> = source
                    .0
                    .iter()
                    .map(|label| LabelRef {
                        name: &label.name,
                        value: &label.value,
                    })
                    .collect();
                let before = account.snapshot();
                assert_eq!(
                    group_hash(&source, names.as_deref(), without, &control, &account).unwrap(),
                    expected
                );
                let owned_work = account.snapshot().work - before.work;
                let after_owned = account.snapshot().work;
                assert_eq!(
                    group_hash_refs(&refs, names.as_deref(), without, &control, &account).unwrap(),
                    expected
                );
                assert_eq!(account.snapshot().work - after_owned, owned_work);
                assert_eq!(account.snapshot().memory, before.memory);
                assert_eq!(source.0.len(), 6);
                assert!(source.0[3].value.is_empty());
                assert_eq!(source.0[5].value.len(), 65_536);
            }
        }
        drop(source);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_preserves_zero_empty_and_delimiter_identity() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let names = [b"a".as_slice(), b"c", b"missing"].map(|name| {
            let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
            owned.extend_from_slice(name);
            owned
        });
        let mut first = OwnedLabels::new(&account, MemoryKind::Workspace);
        first.push(b"a", b"b\xffc\xffd", &account, MemoryKind::Workspace);
        let mut second = OwnedLabels::new(&account, MemoryKind::Workspace);
        second.push(b"a", b"b", &account, MemoryKind::Workspace);
        second.push(b"c", b"d", &account, MemoryKind::Workspace);
        assert_eq!(
            group_hash(&first, Some(&names[..2]), false, &control, &account).unwrap(),
            group_hash(&second, Some(&names[..2]), false, &control, &account).unwrap()
        );
        for grouping in [None, Some(&[][..])] {
            let before = account.snapshot();
            assert_eq!(
                group_hash(&first, grouping, false, &control, &account),
                Ok(0)
            );
            assert_eq!(account.snapshot().work, before.work);
            let cancelled = Control::default();
            cancelled.cancellation.cancel();
            assert_eq!(
                group_hash(&first, grouping, false, &cancelled, &account),
                Err(Interrupted::Cancelled)
            );
        }
        let empty_digest = 0xef46_db37_51d8_e999;
        assert_eq!(
            group_hash(&first, Some(&names[2..]), false, &control, &account),
            Ok(empty_digest)
        );
        assert_eq!(
            group_hash(&second, Some(&names[..2]), true, &control, &account),
            Ok(empty_digest)
        );
        drop((first, second, names));
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_observes_long_scans_and_terminal_interruption() {
        for borrowed in [false, true] {
            for shape in 0..3 {
                let mut terminal_work = 0;
                for boundary in 0..4 {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    match shape {
                        0 => {
                            name.extend_from_slice(b"missing");
                            for position in 0..10_000 {
                                source.push(
                                    format!("tag_{position:05}").as_bytes(),
                                    b"omitted",
                                    &account,
                                    MemoryKind::Workspace,
                                );
                            }
                        }
                        1 => {
                            name.extend_from_slice(b"a");
                            source.push(b"a", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
                        }
                        _ => {
                            name.extend_from_slice(&vec![b'a'; 16_384]);
                            source.push(&name, b"value", &account, MemoryKind::Workspace);
                        }
                    }
                    let refs: Vec<_> = source
                        .0
                        .iter()
                        .map(|label| LabelRef {
                            name: &label.name,
                            value: &label.value,
                        })
                        .collect();
                    let before = account.snapshot();
                    let operation = || {
                        if borrowed {
                            group_hash_refs(
                                &refs,
                                Some(std::slice::from_ref(&name)),
                                false,
                                &control,
                                &account,
                            )
                        } else {
                            group_hash(
                                &source,
                                Some(std::slice::from_ref(&name)),
                                false,
                                &control,
                                &account,
                            )
                        }
                    };
                    let result = match boundary {
                        0 => operation(),
                        3 => {
                            control.cancellation.cancel();
                            operation()
                        }
                        _ => crate::test_storage::interrupt_after_work(
                            &account,
                            &control,
                            if boundary == 1 { 64 } else { terminal_work },
                            operation,
                        ),
                    };
                    let work = account.snapshot().work - before.work;
                    if boundary == 0 {
                        assert!(result.is_ok());
                        terminal_work = work;
                        assert!(terminal_work > 64);
                    } else {
                        assert_eq!(result, Err(Interrupted::Cancelled), "{shape}/{boundary}");
                        if boundary == 2 {
                            assert_eq!(work, terminal_work);
                        } else if boundary == 3 {
                            assert_eq!(work, 0);
                        }
                    }
                    assert_eq!(account.snapshot().memory, before.memory);
                    drop((source, name));
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn copied_group_key_cancellation_releases_omitted_and_partial_byte_walks() {
        for case in 0..3 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
            let mut names = AccountedVec::new(&account, MemoryKind::Workspace);
            match case {
                0 => {
                    for index in 0..10_000 {
                        source.push(
                            format!("tag_{index:05}").as_bytes(),
                            b"omitted",
                            &account,
                            MemoryKind::Workspace,
                        );
                    }
                }
                1 => {
                    source.push(b"a", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    name.extend_from_slice(b"a");
                    names.push(name);
                }
                _ => {
                    let value = vec![b'a'; 16_384];
                    source.push(&value, b"value", &account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    name.extend_from_slice(&value);
                    names.push(name);
                }
            }
            let before = account.snapshot().memory[MemoryKind::Workspace as usize].current;
            let budget = if case == 0 { 64 } else { 8192 };
            let result =
                crate::test_storage::interrupt_after_work(&account, &control, budget, || {
                    copy_group_key(&source, Some(&names), false, &control, &account)
                });
            assert!(matches!(result, Err(Interrupted::Cancelled)), "case {case}");
            assert_eq!(
                account.snapshot().memory[MemoryKind::Workspace as usize].current,
                before
            );
            drop((source, names));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn copied_group_key_polls_after_its_final_accounted_charge() {
        let mut terminal_work = 0;
        for boundary in 0..3 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
            source.push(b"a", b"kept", &account, MemoryKind::Workspace);
            source.push(b"b", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
            let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
            name.extend_from_slice(b"a");
            let before = account.snapshot();
            let operation = || {
                copy_group_key(
                    &source,
                    Some(std::slice::from_ref(&name)),
                    false,
                    &control,
                    &account,
                )
            };
            let result = if boundary == 0 {
                operation()
            } else {
                let budget = if boundary == 1 { 1 } else { terminal_work };
                crate::test_storage::interrupt_after_work(&account, &control, budget, operation)
            };
            if boundary == 0 {
                let labels = result.unwrap();
                assert_eq!(labels.0.len(), 1);
                assert_eq!(&*labels.0[0].name, b"a");
                assert_eq!(&*labels.0[0].value, b"kept");
                terminal_work = account.snapshot().work - before.work;
                assert!(terminal_work > 1 && terminal_work < 65_536);
                drop(labels);
            } else {
                assert!(
                    matches!(result, Err(Interrupted::Cancelled)),
                    "boundary {boundary}"
                );
                if boundary == 2 {
                    assert_eq!(account.snapshot().work - before.work, terminal_work);
                }
            }
            assert_eq!(
                account.snapshot().memory[MemoryKind::Workspace as usize].current,
                before.memory[MemoryKind::Workspace as usize].current
            );
            println!("{{\"group_copy_boundary\":{boundary},\"terminal_work\":{terminal_work}}}");
            drop((source, name));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn long_grouping_names_and_group_lookup_are_observed_and_cancellable() {
        for names in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let result = if names {
                let name = vec![b'a'; 16_384];
                let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
                labels.push(&name, b"value", &account, MemoryKind::Workspace);
                let mut grouping = AccountedVec::new(&account, MemoryKind::Workspace);
                grouping.extend_from_slice(&name);
                crate::test_storage::interrupt_during(&account, &control, || {
                    group_key(&mut labels, Some(&[grouping]), false, &control, &account)
                })
            } else {
                let groups = vec![7u64; 10_000];
                crate::test_storage::interrupt_during(&account, &control, || {
                    group_position(&groups, 8, |hash| *hash, &control, &account).map(|_| ())
                })
            };
            assert_eq!(result, Err(Interrupted::Cancelled));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn compact_heads_match_source_destructive_heads_for_every_four_step_multiplicity() {
        // Pinned engine.go nextValues keeps an unmatched old head rather than skipping it.
        for mut encoding in 0..9usize.pow(4) {
            let mut counts = [PointCounts::default(); 4];
            let mut floats = VecDeque::new();
            let mut histograms = VecDeque::new();
            let mut summary = HeadSummary::default();
            for (time, count) in counts.iter_mut().enumerate() {
                *count = PointCounts([(encoding % 3) as u8, ((encoding / 3) % 3) as u8]);
                encoding /= 9;
                for _ in 0..count.0[0] {
                    floats.push_back(time);
                }
                for _ in 0..count.0[1] {
                    histograms.push_back(time);
                }
                summary.note(*count, time as i64);
            }
            for (time, count) in counts.into_iter().enumerate() {
                let expected = if floats.front() == Some(&time) {
                    floats.pop_front();
                    Some(1)
                } else if histograms.front() == Some(&time) {
                    histograms.pop_front();
                    Some(2)
                } else {
                    None
                };
                let actual = if count.0[0] > 0 && summary.accepts(1, time as i64) {
                    Some(1)
                } else if count.0[1] > 0 && summary.accepts(2, time as i64) {
                    Some(2)
                } else {
                    None
                };
                assert_eq!(actual, expected);
            }
        }
    }

    #[test]
    fn cleanup_guard_counts_matrix_rows_and_balances_its_metadata_owner() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut hashes = AccountedVec::new(&account, MemoryKind::Workspace);
        hashes.extend([7, 3, 9, 3]);
        let guard = MergeGuard::new(hashes, &control, &account).unwrap();
        assert!(guard.checks(3, &control, &account).unwrap());
        for hash in [0, 7, 9, u64::MAX] {
            assert!(!guard.checks(hash, &control, &account).unwrap());
        }
        drop(guard);
        account.snapshot().assert_memory_released();
    }
}
