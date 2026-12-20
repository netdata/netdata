// SPDX-License-Identifier: GPL-3.0-or-later
//! Reject the pinned stringlabels encoder's truncated equality boundary.
use crate::{
    base::accounting::QueryAccounting,
    functions::binary::labels as binary_labels,
    model::result::OwnedLabels,
    plan::evaluator::EvaluationError,
    storage::{Control, Interrupted},
};

pub(crate) const FIELD_BOUNDARY: usize = 1 << 24;
pub(crate) const TOO_LONG: &str = "String too long to encode as label.";

pub(crate) fn is_too_long(error: &EvaluationError) -> bool {
    matches!(error, EvaluationError::Runtime(message) if &message[..] == TOO_LONG.as_bytes())
}

pub(crate) fn fits(length: usize) -> bool {
    length < FIELD_BOUNDARY
}

pub(crate) fn prefix(length: usize) -> ([u8; 4], usize) {
    if length < 255 {
        ([length as u8, 0, 0, 0], 1)
    } else {
        (
            [255, length as u8, (length >> 8) as u8, (length >> 16) as u8],
            4,
        )
    }
}

pub(crate) fn field(
    bytes: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    control.check()?;
    account.work(1);
    field_length(bytes.len(), control, account)
}

pub(crate) fn too_long(
    control: &Control,
    account: &QueryAccounting,
) -> Result<EvaluationError, Interrupted> {
    Ok(EvaluationError::Runtime(binary_labels::formatted(
        format_args!("{TOO_LONG}"),
        control,
        account,
    )?))
}

pub(crate) fn field_length(
    length: usize,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    if !fits(length) {
        return Err(too_long(control, account)?);
    }
    Ok(())
}

pub(crate) fn finalized(
    labels: &OwnedLabels,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    for label in &*labels.0 {
        field(&label.name, control, account)?;
        field(&label.value, control, account)?;
    }
    Ok(())
}
