// SPDX-License-Identifier: GPL-3.0-or-later
//! The labels of a temporary value, which may be borrowed.
use crate::model::result::OwnedLabels;
use std::ops::Deref;

#[derive(Debug)]
pub(crate) enum SampleLabels<'a> {
    Borrowed(&'a OwnedLabels),
    Owned(OwnedLabels),
}

impl SampleLabels<'_> {
    pub(crate) fn as_ref(&self) -> &OwnedLabels {
        match self {
            Self::Borrowed(labels) => labels,
            Self::Owned(labels) => labels,
        }
    }
}

impl From<OwnedLabels> for SampleLabels<'_> {
    fn from(labels: OwnedLabels) -> Self {
        Self::Owned(labels)
    }
}

impl Deref for SampleLabels<'_> {
    type Target = OwnedLabels;

    fn deref(&self) -> &OwnedLabels {
        self.as_ref()
    }
}
