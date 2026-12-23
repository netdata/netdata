// SPDX-License-Identifier: GPL-3.0-or-later
// Exact keys and projections follow pinned stringlabels and resultMetric; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    frontend::{
        ast::{Cardinality, VectorMatching},
        quote,
        token::TokenKind,
    },
    model::result::{OwnedLabel, OwnedLabels, append_bytes_checked},
    plan::rules::EvaluationError,
};
use std::fmt::{self, Write};

pub(crate) fn compare(left: &[u8], right: &[u8], account: &QueryAccounting) -> std::cmp::Ordering {
    compare_with(left, right, Some(account))
}
pub(crate) fn compare_with(
    left: &[u8],
    right: &[u8],
    account: Option<&QueryAccounting>,
) -> std::cmp::Ordering {
    for (left, right) in left.chunks(1024).zip(right.chunks(1024)) {
        if let Some(account) = account {
            account.work(left.len().min(right.len()) as u64);
        }
        let order = left.cmp(right);
        if !order.is_eq() {
            return order;
        }
    }
    left.len().cmp(&right.len())
}

pub(crate) fn same(left: &OwnedLabels, right: &OwnedLabels, account: &QueryAccounting) -> bool {
    if left.0.len() != right.0.len() {
        return false;
    }
    same_iter(left.0.iter(), right.0.iter(), account)
}

pub(crate) fn same_pair(
    left: [&OwnedLabels; 2],
    right: [&OwnedLabels; 2],
    account: &QueryAccounting,
) -> bool {
    let result = same_iter(
        left.into_iter().flat_map(|labels| labels.0.iter()),
        right.into_iter().flat_map(|labels| labels.0.iter()),
        account,
    );
    result
}

fn same_iter<'a, 'b>(
    mut left: impl Iterator<Item = &'a OwnedLabel>,
    mut right: impl Iterator<Item = &'b OwnedLabel>,
    account: &QueryAccounting,
) -> bool {
    loop {
        match (left.next(), right.next()) {
            (Some(left), Some(right)) => {
                if !equal(&left.name, &right.name, account)
                    || !equal(&left.value, &right.value, account)
                {
                    return false;
                }
            }
            (None, None) => return true,
            _ => return false,
        }
    }
}

pub(crate) fn equal(left: &[u8], right: &[u8], account: &QueryAccounting) -> bool {
    equal_with(left, right, |units| account.work(units))
}

fn equal_with(left: &[u8], right: &[u8], mut work: impl FnMut(u64)) -> bool {
    if left.len() != right.len() {
        work(1);
        return false;
    }
    for (left, right) in left.chunks(1024).zip(right.chunks(1024)) {
        work(left.len() as u64);
        if left != right {
            return false;
        }
    }
    true
}

pub(crate) fn named(name: &[u8], names: &[Vec<u8>], account: &QueryAccounting) -> bool {
    for candidate in names {
        if equal(name, candidate, account) {
            return true;
        }
    }
    false
}

pub(crate) fn keep_name(
    name: &[u8],
    names: Option<&[Vec<u8>]>,
    without: bool,
    account: &QueryAccounting,
) -> bool {
    let found = named(name, names.unwrap_or(&[]), account);
    if without {
        name != b"__name__" && !found
    } else {
        found
    }
}

/// Where the labels that a match reads stand in the labels of a row.
#[derive(Clone, Copy)]
pub(crate) struct MatchingPart {
    first: usize,
    end: usize,
    filtered: bool,
}
impl MatchingPart {
    pub(crate) fn new(
        labels: &OwnedLabels,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Result<(Self, u64), EvaluationError> {
        let (mut position, mut first, mut end, mut count) = (0, 0, 0, 0);
        let hash = crate::model::label_hash::full_filtered(labels, account, |label| {
            let keep = keep_name(
                &label.name,
                matching.labels.as_deref(),
                !matching.on,
                account,
            );
            if keep {
                if count == 0 {
                    first = position;
                }
                end = position + 1;
                count += 1;
            }
            position += 1;
            keep
        })?;
        // Interior omissions require filtering; ignored prefixes/suffixes can be trimmed.
        let part = Self {
            first,
            end,
            filtered: count != end - first,
        };
        Ok((part, hash))
    }

    /// The part of `labels`, the row that it was made from.
    pub(crate) fn of(self, labels: &OwnedLabels) -> MatchingLabels<'_> {
        MatchingLabels {
            labels: &labels.0[self.first..self.end],
            filtered: self.filtered,
        }
    }
}

#[derive(Clone, Copy)]
pub(crate) struct MatchingLabels<'a> {
    labels: &'a [OwnedLabel],
    filtered: bool,
}
impl<'a> MatchingLabels<'a> {
    fn next_checked(
        &mut self,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Option<&'a OwnedLabel> {
        while let Some((label, tail)) = self.labels.split_first() {
            self.labels = tail;
            account.work(1);
            if !self.filtered
                || keep_name(
                    &label.name,
                    matching.labels.as_deref(),
                    !matching.on,
                    account,
                )
            {
                return Some(label);
            }
        }
        None
    }
    pub(crate) fn same(
        mut self,
        mut right: Self,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> bool {
        let matched = same_iter(
            std::iter::from_fn(|| self.next_checked(matching, account)),
            std::iter::from_fn(|| right.next_checked(matching, account)),
            account,
        );
        matched
    }
}

pub(crate) fn equal_encoded(
    stored: &[u8],
    operands: [&OwnedLabels; 2],
    account: &QueryAccounting,
) -> bool {
    equal_encoded_with(stored, operands, |units| account.work(units))
}

fn equal_encoded_with(
    mut stored: &[u8],
    operands: [&OwnedLabels; 2],
    mut observe: impl FnMut(u64),
) -> bool {
    // Small prefixes must not each take the query observations lock.
    let mut pending = 0;
    let mut work = |units| {
        pending += units;
        if pending >= 1024 {
            observe(std::mem::take(&mut pending));
        }
    };
    let result = (|| {
        // The caller validates both complete streams before probing any cache entry.
        for label in operands.into_iter().flat_map(|labels| labels.0.iter()) {
            work(1);
            for field in [&*label.name, &*label.value] {
                let (prefix, length) = crate::model::label_encoding::prefix(field.len());
                for part in [&prefix[..length], field] {
                    let Some((head, tail)) = stored.split_at_checked(part.len()) else {
                        work(1);
                        return false;
                    };
                    if !equal_with(head, part, &mut work) {
                        return false;
                    }
                    stored = tail;
                }
            }
        }
        stored.is_empty()
    })();
    if pending != 0 {
        observe(pending);
    }
    result
}

fn field(
    target: &mut Vec<u8>,
    value: &[u8],
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    crate::model::label_encoding::field(value, account)?;
    let (prefix, length) = crate::model::label_encoding::prefix(value.len());
    target.extend_from_slice(&prefix[..length]);
    append_bytes_checked(target, value, account);
    Ok(())
}

pub(crate) fn append(
    target: &mut Vec<u8>,
    labels: &OwnedLabels,
    matching: Option<&VectorMatching>,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    append_selected(target, labels, matching, None, account)
}

pub(crate) fn append_without(
    target: &mut Vec<u8>,
    labels: &OwnedLabels,
    excluded: &[u8],
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    append_selected(target, labels, None, Some(excluded), account)
}

fn append_selected(
    target: &mut Vec<u8>,
    labels: &OwnedLabels,
    matching: Option<&VectorMatching>,
    excluded: Option<&[u8]>,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    for label in &*labels.0 {
        account.work(1);
        if excluded.is_some_and(|excluded| &*label.name == excluded) {
            continue;
        }
        if let Some(matching) = matching
            && !keep_name(
                &label.name,
                matching.labels.as_deref(),
                !matching.on,
                account,
            )
        {
            continue;
        }
        field(target, &label.name, account)?;
        field(target, &label.value, account)?;
    }
    Ok(())
}

pub(crate) fn matched(
    labels: &OwnedLabels,
    matching: &VectorMatching,
    account: &QueryAccounting,
) -> OwnedLabels {
    let mut result = labels.copy_checked(account);
    result.retain_labels_checked(account, |label| {
        keep_name(
            &label.name,
            matching.labels.as_deref(),
            !matching.on,
            account,
        )
    });
    result
}

pub(crate) fn projected(
    left: &OwnedLabels,
    right: &OwnedLabels,
    operator: TokenKind,
    matching: &VectorMatching,
    drop_name: bool,
    account: &QueryAccounting,
) -> OwnedLabels {
    if matching.cardinality == Cardinality::OneToOne
        && matching
            .include
            .as_ref()
            .is_none_or(|fields| fields.is_empty())
    {
        // Go deletes the reserved labels through its builder (`resultMetric`, engine.go 3439-3442),
        // never through `DropReserved`: an empty first label name is no failure here.
        let remove_reserved =
            drop_name || crate::functions::binary::value::changes_metadata(operator);
        return left.copy_filtered_checked(account, |label| {
            if remove_reserved && crate::plan::rules::metadata(&label.name) {
                return false;
            }
            let selected = named(
                &label.name,
                matching.labels.as_deref().unwrap_or(&[]),
                account,
            );
            if matching.on { selected } else { !selected }
        });
    }
    let mut result = left.copy_checked(account);
    if drop_name || crate::functions::binary::value::changes_metadata(operator) {
        result.retain_labels_checked(account, |label| !crate::plan::rules::metadata(&label.name));
    }
    if matching.cardinality == Cardinality::OneToOne {
        result.retain_labels_checked(account, |label| {
            let selected = named(
                &label.name,
                matching.labels.as_deref().unwrap_or(&[]),
                account,
            );
            if matching.on { selected } else { !selected }
        });
    }
    for name in matching.include.as_deref().unwrap_or(&[]) {
        let value = right.get_checked(name, account);
        result.set(name, value, account);
    }
    result
}

pub(crate) struct Writer<'a> {
    bytes: &'a mut Vec<u8>,
    account: &'a QueryAccounting,
}
impl Write for Writer<'_> {
    fn write_str(&mut self, value: &str) -> fmt::Result {
        append_bytes_checked(self.bytes, value.as_bytes(), self.account);
        Ok(())
    }
}

pub(crate) fn render(labels: &OwnedLabels, account: &QueryAccounting) -> std::vec::Vec<u8> {
    let mut bytes = vec![b'{'];
    for (position, label) in labels.0.iter().enumerate() {
        if position != 0 {
            bytes.extend_from_slice(b", ");
        }
        let mut legacy = !label.name.is_empty()
            && (label.name[0].is_ascii_alphabetic() || label.name[0] == b'_');
        for chunk in label.name.chunks(1024) {
            account.work(chunk.len() as u64);
            legacy &= chunk
                .iter()
                .all(|byte| byte.is_ascii_alphanumeric() || *byte == b'_');
        }
        if legacy {
            append_bytes_checked(&mut bytes, &label.name, account);
        } else {
            quoted(&mut bytes, &label.name, account);
        }
        bytes.push(b'=');
        quoted(&mut bytes, &label.value, account);
    }
    bytes.push(b'}');
    bytes
}
pub(crate) fn quoted(bytes: &mut Vec<u8>, value: &[u8], account: &QueryAccounting) {
    write_checked(bytes, account, |writer| quote::write_bytes(value, writer))
}

pub(crate) fn formatted(arguments: fmt::Arguments<'_>, account: &QueryAccounting) -> Vec<u8> {
    let mut bytes = Vec::new();
    write_checked(&mut bytes, account, |writer| writer.write_fmt(arguments));
    bytes
}

pub(crate) fn write_checked(
    bytes: &mut Vec<u8>,
    account: &QueryAccounting,
    write: impl FnOnce(&mut Writer<'_>) -> fmt::Result,
) {
    write(&mut Writer { bytes, account }).expect("byte writer");
}

#[cfg(test)]
mod projection_tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    fn labels(values: &[(&[u8], &[u8])]) -> OwnedLabels {
        let mut result = OwnedLabels::new();
        for (name, value) in values {
            result.push(name, value);
        }
        result
    }

    fn matching(name: &[u8]) -> VectorMatching {
        let field = name.to_vec();
        let fields = vec![field];
        VectorMatching {
            on: true,
            labels: Some(fields),
            ..Default::default()
        }
    }

    fn matching_view<'a>(
        labels: &'a OwnedLabels,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Result<(MatchingLabels<'a>, u64), EvaluationError> {
        let (part, hash) = MatchingPart::new(labels, matching, account)?;
        Ok((part.of(labels), hash))
    }

    #[test]
    fn matching_views_keep_canonical_identity_raw_order_and_interleaved_omissions() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let inputs: &[&[(&[u8], &[u8])]] = &[
            &[],
            &[(b"__name__", b"m")],
            &[(b"a", b"v"), (b"c", b"\0\xff")],
            &[
                (b"b", b"ignored"),
                (b"a", b"v"),
                (b"c", b"\0\xff"),
                (b"z", b"tail"),
            ],
            &[(b"a", b"v"), (b"b", b"ignored"), (b"c", b"\0\xff")],
            &[(b"c", b"\0\xff"), (b"a", b"v")],
            &[(b"a", b"v"), (b"__name__", b"m"), (b"c", b"\0\xff")],
            &[(b"a", b"v"), (b"c", b"\0\xfe")],
            &[(b"", b"v")],
            &[(b"ab", b"c")],
            &[(b"a", b"bc")],
            &[(b"\xff\0", b"\0\xff")],
        ];
        let sources = inputs
            .iter()
            .map(|fields| labels(fields))
            .collect::<Vec<_>>();
        let configurations: &[(&[&[u8]], bool)] = &[
            (&[], true),
            (&[], false),
            (&[b"a", b"c"], true),
            (&[b"b"], false),
            (&[b"__name__"], true),
            (&[b"__name__"], false),
        ];
        let mut comparisons = 0;
        for (names, on) in configurations {
            let mut fields = Vec::new();
            for name in *names {
                let field = name.to_vec();
                fields.push(field);
            }
            let matching = VectorMatching {
                on: *on,
                labels: Some(fields),
                ..Default::default()
            };
            let encoded = sources
                .iter()
                .map(|source| {
                    let mut key = Vec::new();
                    append(&mut key, source, Some(&matching), &account).unwrap();
                    key
                })
                .collect::<Vec<_>>();
            let views = sources
                .iter()
                .zip(&encoded)
                .map(|(source, key)| {
                    let (view, hash) = matching_view(source, &matching, &account).unwrap();
                    assert_eq!(hash, crate::model::label_hash::bytes(key, &account));
                    view
                })
                .collect::<Vec<_>>();
            if *on && *names == [b"a".as_slice(), b"c".as_slice()] {
                assert_eq!(
                    views.iter().map(|view| view.filtered).collect::<Vec<_>>(),
                    [
                        false, false, false, false, true, false, true, false, false, false, false,
                        false
                    ]
                );
            }
            for (left, a) in views.iter().enumerate() {
                for (right, b) in views.iter().enumerate() {
                    assert_eq!(
                        a.same(*b, &matching, &account),
                        encoded[left] == encoded[right]
                    );
                    comparisons += 1;
                }
            }
        }
        assert_eq!(comparisons, 864);
    }

    #[test]
    fn matching_views_agree_whether_or_not_labels_are_filtered() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut matching = matching(b"a");
        let name = b"c".to_vec();
        matching.labels.as_mut().unwrap().push(name);
        for width in [1, 254, 255, 1023, 1024, 32769] {
            let value = vec![255; width];
            let interleaved = labels(&[
                (b"a", &value),
                (b"b", &value),
                (b"c", b"tail"),
                (b"z", &value),
            ]);
            let contiguous = labels(&[(b"a", &value), (b"c", b"tail")]);
            let (left, hash) = matching_view(&interleaved, &matching, &account).unwrap();
            let (right, other_hash) = matching_view(&contiguous, &matching, &account).unwrap();
            assert_eq!(hash, other_hash);
            assert!(left.filtered && !right.filtered);
            assert!(left.same(right, &matching, &account));
        }
    }

    #[test]
    fn matching_views_validate_selected_fields_and_leave_omitted_fields_unencoded() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let matching = matching(b"keep");
        let base = labels(&[(b"keep", b"value")]);
        let (expected, hash) = matching_view(&base, &matching, &account).unwrap();
        let bytes = vec![b'x'; crate::model::label_encoding::FIELD_BOUNDARY];
        for oversized_name in [false, true] {
            let source = labels(&[
                (b"keep", b"value"),
                (
                    if oversized_name { &bytes } else { b"omitted" },
                    if oversized_name { b"v" } else { &bytes },
                ),
            ]);
            let (view, actual) = matching_view(&source, &matching, &account).unwrap();
            assert_eq!(actual, hash);
            assert!(!view.filtered);
            assert!(view.same(expected, &matching, &account));
            let result = matching_view(&source, &VectorMatching::default(), &account);
            assert!(matches!(result, Err(EvaluationError::Runtime(ref message))
                if &**message == crate::model::label_encoding::TOO_LONG.as_bytes()));
        }
    }

    #[test]
    fn borrowed_keys_keep_canonical_boundaries_split_aliases_and_complete_bytes() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let empty = OwnedLabels::new();
        for (width, prefix) in [
            (1, &[1][..]),
            (31, &[31][..]),
            (32, &[32][..]),
            (33, &[33][..]),
            (254, &[254][..]),
            (255, &[255, 255, 0, 0][..]),
            (256, &[255, 0, 1, 0][..]),
            (32767, &[255, 255, 127, 0][..]),
            (32768, &[255, 0, 128, 0][..]),
            (32769, &[255, 1, 128, 0][..]),
        ] {
            let name = vec![b'n'; width];
            let value = vec![255; width];
            let fields: &[(&[u8], &[u8])] =
                &[(b"first", b"x"), (&name, &value), (b"tail", &[0, 255])];
            let source = labels(fields);
            let mut encoded = Vec::new();
            append(&mut encoded, &source, None, &account).unwrap();
            let mut expected = vec![5];
            expected.extend_from_slice(b"first\x01x");
            expected.extend_from_slice(prefix);
            expected.extend_from_slice(&name);
            expected.extend_from_slice(prefix);
            expected.extend_from_slice(&value);
            expected.extend_from_slice(&[4, b't', b'a', b'i', b'l', 2, 0, 255]);
            assert_eq!(&*encoded, &expected);
            let hash = crate::model::label_hash::bytes(&expected, &account);
            assert_eq!(
                crate::model::label_hash::full(&source, &account).unwrap(),
                hash
            );
            let mut trailing = expected.clone();
            trailing.push(0);
            let mut noncanonical = vec![255, 5, 0, 0];
            noncanonical.extend_from_slice(&expected[1..]);
            for split in 0..=fields.len() {
                let left = labels(&fields[..split]);
                let right = labels(&fields[split..]);
                let operands = [&left, &right];
                assert_eq!(
                    crate::model::label_hash::full_pair(&left, &right, &account).unwrap(),
                    hash
                );
                let start = account.snapshot().work;
                assert!(equal_encoded(&encoded, operands, &account));
                let work = account.snapshot().work - start;
                assert_eq!(work, (expected.len() + fields.len()) as u64);
                assert!(same_pair(operands, [&source, &empty], &account));
                assert!(same_pair([&empty, &source], operands, &account));
                assert!(!same_pair(operands, [&source; 2], &account));
                for malformed in [
                    &expected[..0],
                    &expected[..1],
                    &expected[..expected.len() - 1],
                    &trailing,
                    &noncanonical,
                ] {
                    assert!(!equal_encoded(malformed, operands, &account));
                }
            }
        }
    }

    #[test]
    fn byte_comparisons_count_the_bytes_they_compare() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        for width in [0, 1, 1023, 1024, 1025, 2049] {
            let left = vec![b'x'; width];
            let mut changed = left.clone();
            if let Some(last) = changed.last_mut() {
                *last = b'y';
            }
            let longer = vec![b'x'; width + 1];
            for right in [&left, &changed, &longer] {
                let before = account.snapshot();
                assert_eq!(compare(&left, right, &account), left.cmp(right));
                assert_eq!(account.snapshot().work - before.work, width as u64);
                assert_eq!(compare_with(&left, right, None), left.cmp(right));
                let before_equal = account.snapshot().work;
                assert_eq!(equal(&left, right, &account), left == *right);
                assert_eq!(
                    account.snapshot().work - before_equal,
                    if left.len() == right.len() {
                        width as u64
                    } else {
                        1
                    }
                );
            }
        }
    }

    #[test]
    fn shared_label_equality_handles_empty_sets_and_pairs() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let empty = OwnedLabels::new();
        let value = vec![255; 4097];
        let source = labels(&[(b"first", b"x"), (b"value", &value)]);
        assert!(same(&empty, &empty, &account));
        assert!(!same(&empty, &source, &account));
        assert!(same_pair([&empty; 2], [&empty; 2], &account));
        let before = account.snapshot();
        assert!(same_pair([&source, &empty], [&empty, &source], &account));
        let work = account.snapshot().work - before.work;
        assert!(work > 0);
    }

    #[test]
    fn borrowed_key_comparisons_count_their_work_in_batches() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        for width in [1, 254, 255, 1023, 1024, 1025, 32769] {
            let value = vec![b'x'; width];
            let left = labels(&[(b"a", &value)]);
            let right = labels(&[(b"b", &value)]);
            let operands = [&left, &right];
            let mut encoded = Vec::new();
            for source in operands {
                append(&mut encoded, source, None, &account).unwrap();
            }
            let expected_work = (encoded.len() + 2) as u64;
            let before = account.snapshot();
            let mut updates = Vec::new();
            assert!(equal_encoded_with(&encoded, operands, |units| {
                updates.push(units);
                account.work(units);
            }));
            assert_eq!(updates.iter().sum::<u64>(), expected_work);
            assert!(updates.len() as u64 <= expected_work.div_ceil(1024));
            assert!(updates.iter().all(|units| (1..=2047).contains(units)));
            assert_eq!(account.snapshot().work - before.work, expected_work);
        }
        let left = labels(&[(b"a", b"x")]);
        let right = labels(&[(b"b", b"y")]);
        let operands = [&left, &right];
        for (stored, matched, expected_work) in [
            (&b"\x01a\x01x\x01b\x01y"[..], true, 10),
            (&b""[..], false, 2),
            (&b"\x02a\x01x\x01b\x01y"[..], false, 2),
            (&b"\x01z\x01x\x01b\x01y"[..], false, 3),
            (&b"\x01a\x01z\x01b\x01y"[..], false, 5),
            (&b"\x01a"[..], false, 4),
            (&b"\x01a\x01x\x01b\x01"[..], false, 10),
            (&b"\x01a\x01x\x01b\x01y\x00"[..], false, 10),
        ] {
            let start = account.snapshot().work;
            let mut updates = Vec::new();
            assert_eq!(
                equal_encoded_with(stored, operands, |units| {
                    updates.push(units);
                    account.work(units);
                }),
                matched
            );
            assert_eq!(updates, [expected_work]);
            assert_eq!(account.snapshot().work - start, expected_work);
        }
        let empty = labels(&[]);
        let before = account.snapshot().work;
        for (stored, expected) in [(&b""[..], true), (&b"x"[..], false)] {
            assert_eq!(
                equal_encoded_with(stored, [&empty, &empty], |_| {
                    panic!("empty operands do not charge byte work")
                }),
                expected
            );
        }
        assert_eq!(account.snapshot().work, before);
    }

    #[test]
    fn one_to_one_projection_removes_reserved_labels_without_failing() {
        // Go deletes reserved labels through its builder (engine.go 3439-3442): an empty first
        // name is no failure.
        for operator in [TokenKind::DIV, TokenKind::EQLC] {
            for drop_name in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let source = labels(&[
                    (b"", b"generated"),
                    (b"__name__", b"m"),
                    (b"__type__", b"gauge"),
                    (b"__unit__", b"KiB"),
                    (b"instance", b"a"),
                ]);
                let matching = matching(b"instance");
                let outcome = projected(&source, &source, operator, &matching, drop_name, &account);
                let output = outcome;
                assert_eq!(output.0.len(), 1);
                assert_eq!(&*output.0[0].name, b"instance");
                assert_eq!(&*output.0[0].value, b"a");
            }
        }
    }

    #[test]
    fn compact_projection_keeps_matching_and_group_include_semantics() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let source = labels(&[
            (b"__name__", b"m"),
            (b"__type__", b"gauge"),
            (b"__unit__", b"KiB"),
            (b"instance", b"a"),
            (b"job", b"worker"),
            (b"opaque", &[0, 255]),
        ]);
        for operator in [TokenKind::DIV, TokenKind::EQLC] {
            for drop_name in [false, true] {
                for on in [false, true] {
                    for empty_fields in [false, true] {
                        let mut matching = matching(b"instance");
                        matching.on = on;
                        if empty_fields {
                            matching.labels.as_mut().unwrap().clear();
                        }
                        let result =
                            projected(&source, &source, operator, &matching, drop_name, &account);
                        let actual: Vec<_> = result
                            .0
                            .iter()
                            .map(|label| (label.name.to_vec(), label.value.to_vec()))
                            .collect();
                        let expected: Vec<_> = source
                            .0
                            .iter()
                            .filter(|label| {
                                (!(drop_name || operator == TokenKind::DIV)
                                    || !matches!(
                                        &*label.name,
                                        b"__name__" | b"__type__" | b"__unit__"
                                    ))
                                    && (if on {
                                        !empty_fields && &*label.name == b"instance"
                                    } else {
                                        empty_fields || &*label.name != b"instance"
                                    })
                            })
                            .map(|label| (label.name.to_vec(), label.value.to_vec()))
                            .collect();
                        assert_eq!(actual, expected);
                    }
                }
            }
        }
        let other = labels(&[(b"instance", b"b"), (b"new", b"included")]);
        for cardinality in [
            Cardinality::OneToOne,
            Cardinality::ManyToOne,
            Cardinality::OneToMany,
        ] {
            let mut matching = matching(b"instance");
            matching.cardinality = cardinality;
            let mut include = Vec::new();
            for name in [b"instance".as_slice(), b"job", b"new"] {
                let field = name.to_vec();
                include.push(field);
            }
            matching.include = Some(include);
            let output = projected(&source, &other, TokenKind::DIV, &matching, false, &account);
            let actual: Vec<_> = output
                .0
                .iter()
                .map(|label| (label.name.to_vec(), label.value.to_vec()))
                .collect();
            let mut expected = vec![
                (b"instance".to_vec(), b"b".to_vec()),
                (b"new".to_vec(), b"included".to_vec()),
            ];
            if cardinality != Cardinality::OneToOne {
                expected.push((b"opaque".to_vec(), vec![0, 255]));
            }
            assert_eq!(actual, expected);
        }
    }
}
