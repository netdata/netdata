// SPDX-License-Identifier: GPL-3.0-or-later
//! Whole-query descriptors retain labels and ordinals, never raw sample timelines.
use crate::{
    base::accounting::QueryAccounting, model::label_hash, model::result::OwnedLabels,
    plan::rules::EvaluatedSample, storage::LabelRef, support::heap_sort,
};

pub(crate) struct GroupDescriptor {
    pub(crate) hash: u64,
    pub(crate) labels: OwnedLabels,
}

pub(crate) struct Descriptor {
    pub(crate) labels: OwnedLabels,
    pub(crate) ordinal: usize,
    pub(crate) hash: u64,
    pub(crate) kinds: u8,
}

impl Descriptor {
    // The low two bits are sample kinds. This metadata-only slot can produce neither kind.
    const UNAVAILABLE: u8 = 4;
    pub(crate) fn unavailable(ordinal: usize) -> Self {
        Self {
            ordinal,
            labels: OwnedLabels::new(),
            hash: 0,
            kinds: Self::UNAVAILABLE,
        }
    }

    pub(crate) fn available(&self) -> bool {
        self.kinds != Self::UNAVAILABLE
    }

    /// The sample that answers the request for this row borrows the row's own labels, so there is
    /// nothing to compare in a release build.
    pub(crate) fn debug_assert_own_sample(&self, sample: &EvaluatedSample<'_>) {
        debug_assert_eq!(self.ordinal, sample.ordinal);
        debug_assert!(std::ptr::eq(&self.labels, sample.labels.as_ref()));
    }
}

pub(crate) struct MergeGuard {
    hashes: Vec<u64>,
}
impl MergeGuard {
    pub(crate) fn new(mut hashes: Vec<u64>, account: &QueryAccounting) -> Self {
        heap_sort::sort(&mut hashes, account, u64::cmp);
        let (mut position, mut end) = (0, 0);
        while position < hashes.len() {
            let hash = hashes[position];
            let start = position;
            while position < hashes.len() && hashes[position] == hash {
                account.work(1);
                position += 1;
            }
            if position - start > 1 {
                hashes[end] = hash;
                end += 1;
            }
        }
        hashes.truncate(end);
        Self { hashes }
    }
    pub(crate) fn is_empty(&self) -> bool {
        self.hashes.is_empty()
    }
    pub(crate) fn checks(&self, hash: u64, account: &QueryAccounting) -> bool {
        let (mut left, mut right) = (0, self.hashes.len());
        while left < right {
            account.work(1);
            let middle = left + (right - left) / 2;
            match self.hashes[middle].cmp(&hash) {
                std::cmp::Ordering::Less => left = middle + 1,
                std::cmp::Ordering::Greater => right = middle,
                std::cmp::Ordering::Equal => return true,
            }
        }
        false
    }
}

#[cfg(test)]
pub(crate) fn group_key(
    labels: &mut OwnedLabels,
    grouping: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
) {
    labels.retain_labels_checked(account, |label| {
        crate::model::label_sets::keep_name(&label.name, grouping, without, account)
    })
}

pub(crate) fn copy_group_key(
    labels: &OwnedLabels,
    grouping: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
) -> OwnedLabels {
    let result = labels.copy_filtered_checked(account, |label| {
        crate::model::label_sets::keep_name(&label.name, grouping, without, account)
    });
    result
}

pub(crate) fn group_hash(
    labels: &OwnedLabels,
    grouping: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
) -> u64 {
    group_hash_with(
        labels.0.iter().map(|label| LabelRef {
            name: &label.name,
            value: &label.value,
        }),
        grouping,
        without,
        account,
        |_| {},
    )
}

pub(crate) fn group_hash_refs(
    labels: &[LabelRef<'_>],
    grouping: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
) -> u64 {
    group_hash_with(labels.iter().copied(), grouping, without, account, |_| {})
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
        grouping: Option<&[Vec<u8>]>,
        without: bool,
        account: &QueryAccounting,
    ) -> Self {
        if source.0.len() > u64::BITS as usize {
            // Keep the original walk rather than retaining an unbounded selection map.
            return Self::copied(source, grouping, without, account);
        }
        let (mut bits, mut bit) = (0u64, 1u64);
        let hash = group_hash_with(
            source.0.iter().map(|label| LabelRef {
                name: &label.name,
                value: &label.value,
            }),
            grouping,
            without,
            account,
            |keep| {
                if keep {
                    bits |= bit;
                }
                bit <<= 1;
            },
        );
        Self {
            hash,
            labels: PreparedGroupLabels::Selected { source, bits },
        }
    }

    pub(crate) fn copied(
        source: &'a OwnedLabels,
        grouping: Option<&[Vec<u8>]>,
        without: bool,
        account: &QueryAccounting,
    ) -> Self {
        let labels = copy_group_key(source, grouping, without, account);
        let hash = if !without && grouping.is_none_or(|names| names.is_empty()) {
            0
        } else {
            label_hash::grouping(&labels, account)
        };
        Self {
            hash,
            labels: PreparedGroupLabels::Copied(labels),
        }
    }

    pub(crate) fn hash(&self) -> u64 {
        self.hash
    }

    pub(crate) fn into_owned(self, account: &QueryAccounting) -> OwnedLabels {
        match self.labels {
            PreparedGroupLabels::Copied(labels) => labels,
            PreparedGroupLabels::Selected { source, mut bits } => {
                let labels = source.copy_filtered_checked(account, |_| {
                    let keep = bits & 1 != 0;
                    bits >>= 1;
                    keep
                });
                labels
            }
        }
    }
}

fn group_hash_with<'a>(
    labels: impl Iterator<Item = LabelRef<'a>>,
    grouping: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
    mut selected: impl FnMut(bool),
) -> u64 {
    if !without && grouping.is_none_or(|names| names.is_empty()) {
        return 0;
    }
    label_hash::grouping_filtered(labels, account, |label| {
        let keep = crate::model::label_sets::keep_name(label.name, grouping, without, account);
        selected(keep);
        keep
    })
}

#[cfg(test)]
mod tests {

    use super::*;
    use crate::base::accounting::EngineAccounting;
    #[test]
    fn copied_group_keys_keep_named_metadata_and_source_order() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut source = OwnedLabels::new();
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b"first"),
            (b"b", b"value"),
        ] {
            source.push(name, value);
        }
        let names =
            [b"a".as_slice(), b"__name__", b"__type__", b"__unit__"].map(|name| name.to_vec());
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
            let copied = copy_group_key(&source, grouping, without, &account);
            assert_eq!(
                copied
                    .0
                    .iter()
                    .map(|label| &*label.name)
                    .collect::<Vec<_>>(),
                expected
            );
            let mut transferred = source.copy_checked(&account);
            group_key(&mut transferred, grouping, without, &account);
            assert_eq!(copied.compare(&transferred), std::cmp::Ordering::Equal);
        }
        assert_eq!(source.0.len(), 5);
    }

    #[test]
    fn borrowed_group_hash_matches_copied_keys() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut source = OwnedLabels::new();
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b"first"),
            (b"b", b"kept"),
        ] {
            source.push(name, value);
        }
        source.push(b"z", &vec![b'x'; 65_536]);
        let groupings: [Option<&[&[u8]]>; 6] = [
            None,
            Some(&[]),
            Some(&[b"missing"]),
            Some(&[b"a", b"a"]),
            Some(&[b"b", b"__name__", b"a", b"__type__", b"__unit__"]),
            Some(&[b"z", b"a", b"z"]),
        ];
        for names in groupings {
            let names: Option<Vec<_>> =
                names.map(|names| names.iter().map(|name| name.to_vec()).collect());
            for without in [false, true] {
                let expected = {
                    let copied = copy_group_key(&source, names.as_deref(), without, &account);
                    if !without && names.as_ref().is_none_or(|names| names.is_empty()) {
                        0
                    } else {
                        label_hash::grouping(&copied, &account)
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
                    group_hash(&source, names.as_deref(), without, &account),
                    expected
                );
                let owned_work = account.snapshot().work - before.work;
                let after_owned = account.snapshot().work;
                assert_eq!(
                    group_hash_refs(&refs, names.as_deref(), without, &account),
                    expected
                );
                assert_eq!(account.snapshot().work - after_owned, owned_work);
                assert_eq!(source.0.len(), 6);
                assert_eq!(source.0[5].value.len(), 65_536);
            }
        }
    }

    #[test]
    fn group_hash_preserves_zero_empty_and_delimiter_identity() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let names = [b"a".as_slice(), b"c", b"missing"].map(|name| name.to_vec());
        let mut first = OwnedLabels::new();
        first.push(b"a", b"b\xffc\xffd");
        let mut second = OwnedLabels::new();
        second.push(b"a", b"b");
        second.push(b"c", b"d");
        assert_eq!(
            group_hash(&first, Some(&names[..2]), false, &account),
            group_hash(&second, Some(&names[..2]), false, &account)
        );
        for grouping in [None, Some(&[][..])] {
            let before = account.snapshot();
            assert_eq!(group_hash(&first, grouping, false, &account), 0);
            assert_eq!(account.snapshot().work, before.work);
        }
        let empty_digest = 0xef46_db37_51d8_e999;
        assert_eq!(
            group_hash(&first, Some(&names[2..]), false, &account),
            empty_digest
        );
        assert_eq!(
            group_hash(&second, Some(&names[..2]), true, &account),
            empty_digest
        );
    }

    #[test]
    fn cleanup_guard_counts_matrix_rows() {
        let account = EngineAccounting::default().query();
        let hashes = vec![7, 3, 9, 3];
        let guard = MergeGuard::new(hashes, &account);
        assert!(guard.checks(3, &account));
        for hash in [0, 7, 9, u64::MAX] {
            assert!(!guard.checks(hash, &account));
        }
    }
}
