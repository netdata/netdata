// SPDX-License-Identifier: GPL-3.0-or-later
// Derived from Prometheus stringlabels; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    model::result::{LabelSet, OwnedLabels},
    plan::rules::EvaluationError,
    storage::LabelRef,
};
use std::hash::Hasher;
use twox_hash::XxHash64;

struct Digest(XxHash64);

impl Digest {
    fn new() -> Self {
        Self(XxHash64::with_seed(0))
    }

    fn write(&mut self, bytes: &[u8]) {
        self.0.write(bytes);
    }

    fn finish(&self) -> u64 {
        self.0.finish()
    }

    fn field(&mut self, bytes: &[u8], account: &QueryAccounting) {
        account.work(bytes.len() as u64);
        self.write(bytes);
    }

    fn grouping_label(&mut self, label: LabelRef<'_>, account: &QueryAccounting) {
        self.field(label.name, account);
        self.write(&[255]);
        self.field(label.value, account);
        self.write(&[255]);
    }

    fn sized_field(
        &mut self,
        bytes: &[u8],
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        crate::model::label_encoding::field(bytes, account)?;
        let (prefix, length) = crate::model::label_encoding::prefix(bytes.len());
        self.write(&prefix[..length]);
        self.field(bytes, account);
        Ok(())
    }
}

/// The last step of XXH64. It spreads the bits of a number that is not a good hash.
pub(crate) fn avalanche(mut hash: u64) -> u64 {
    const P2: u64 = 14_029_467_366_897_019_727;
    const P3: u64 = 1_609_587_929_392_839_161;
    hash ^= hash >> 33;
    hash = hash.wrapping_mul(P2);
    hash ^= hash >> 29;
    hash = hash.wrapping_mul(P3);
    hash ^ (hash >> 32)
}

pub(crate) fn bytes(bytes: &[u8], account: &QueryAccounting) -> u64 {
    let mut digest = Digest::new();
    digest.field(bytes, account);
    digest.finish()
}

pub(crate) fn grouping(labels: &OwnedLabels, account: &QueryAccounting) -> u64 {
    let mut digest = Digest::new();
    for label in labels.0.iter() {
        digest.grouping_label(
            LabelRef {
                name: &label.name,
                value: &label.value,
            },
            account,
        );
    }
    digest.finish()
}

pub(crate) fn grouping_filtered<'a>(
    labels: impl Iterator<Item = LabelRef<'a>>,
    account: &QueryAccounting,
    mut keep: impl FnMut(LabelRef<'a>) -> bool,
) -> u64 {
    let mut digest = Digest::new();
    for label in labels {
        account.work(1);
        if keep(label) {
            digest.grouping_label(label, account);
        }
    }
    digest.finish()
}

pub(crate) fn full(
    labels: &OwnedLabels,
    account: &QueryAccounting,
) -> Result<u64, EvaluationError> {
    full_views(
        (0..labels.label_count()).map(|index| labels.label_at(index)),
        account,
    )
}

pub(crate) fn full_filtered<'a>(
    labels: &'a (impl LabelSet + ?Sized),
    account: &QueryAccounting,
    mut keep: impl FnMut(LabelRef<'a>) -> bool,
) -> Result<u64, EvaluationError> {
    let mut digest = Digest::new();
    for index in 0..labels.label_count() {
        let label = labels.label_at(index);
        account.work(1);
        if keep(label) {
            digest.sized_field(label.name, account)?;
            digest.sized_field(label.value, account)?;
        }
    }
    Ok(digest.finish())
}

pub(crate) fn full_views<'a>(
    labels: impl Iterator<Item = LabelRef<'a>>,
    account: &QueryAccounting,
) -> Result<u64, EvaluationError> {
    let mut digest = Digest::new();
    for label in labels {
        digest.sized_field(label.name, account)?;
        digest.sized_field(label.value, account)?;
    }
    Ok(digest.finish())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn original_zero_seed_digest_vectors_keep_every_chunk_partition() {
        // Pinned xxhash_test.go TestAll zero-seed assertions.
        for (text, expected) in [
            ("", 0xef46db3751d8e999),
            ("a", 0xd24ec4f1a98c6e5b),
            ("as", 0x1c330fb2d66be179),
            ("asd", 0x631c37ce72a97393),
            ("asdf", 0x415872f599cea71e),
            (
                "Call me Ishmael. Some years ago--never mind how long precisely-",
                0x02a2e85470d6fd96,
            ),
        ] {
            for chunk in 1..=text.len().max(1) {
                let mut digest = Digest::new();
                for bytes in text.as_bytes().chunks(chunk) {
                    digest.write(bytes);
                }
                assert_eq!(digest.finish(), expected, "{text:?}, chunk={chunk}");
            }
        }
    }
}
