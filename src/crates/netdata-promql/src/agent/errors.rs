// SPDX-License-Identifier: GPL-3.0-or-later
//! What the engine says when the Agent cannot give its data.
use netdata_agent::{CursorError, Interrupted, LabelsError, ReadCause, ReadError, Stop};
use netdata_promql_engine::storage::{self, StorageError};

pub(super) fn stopped(why: Interrupted) -> StorageError {
    StorageError::Interrupted(match why {
        Interrupted::Cancelled => storage::Interrupted::Cancelled,
        Interrupted::Deadline => storage::Interrupted::Deadline,
    })
}

pub(super) fn check(stop: &Stop<'_>) -> Result<(), StorageError> {
    stop.check().map_err(stopped)
}

pub(super) fn host_not_loaded() -> StorageError {
    StorageError::Provider(b"initial host metadata load is unavailable".into())
}

pub(super) fn labels(error: LabelsError) -> StorageError {
    match error {
        LabelsError::Interrupted(why) => stopped(why),
        LabelsError::Failed => {
            StorageError::Provider(b"cannot load archived chart labels into contexts".into())
        }
    }
}

/// A read that ends because of `stop` is an interruption. When the storage gives up by itself, it is a failure.
#[cold]
pub(super) fn read(error: ReadError, stop: &Stop<'_>) -> StorageError {
    if let (ReadCause::Cancelled, Some(why)) = (error.cause, stop.interrupted()) {
        return stopped(why);
    }
    let cause = match error.cause {
        ReadCause::Unknown => "unknown",
        ReadCause::Cancelled => "cancelled",
        ReadCause::Io => "I/O",
        ReadCause::Extent => "extent",
        ReadCause::Checksum => "checksum",
        ReadCause::Decompression => "decompression",
        ReadCause::Descriptor => "descriptor",
        ReadCause::Payload => "payload",
        ReadCause::Expired => "expired retention",
    };
    let ReadError {
        file,
        block,
        slot,
        system_errno,
        ..
    } = error;
    let place = format!("file {file}, block {block}, slot {slot}, errno {system_errno}");
    StorageError::Provider(format!("dbengine {cause} error ({place})").into())
}

/// `read_error` is what the cursor says about [`CursorError::Read`].
pub(super) fn cursor(
    error: CursorError,
    read_error: Option<ReadError>,
    stop: &Stop<'_>,
) -> StorageError {
    match (error, read_error) {
        (CursorError::Read, Some(error)) => read(error, stop),
        (CursorError::Read, None) => StorageError::Invalid("a failed cursor without a cause"),
        (CursorError::OutsideWindow, _) => {
            StorageError::Provider(b"window outside retained input".into())
        }
        (CursorError::NoReplay, _) => {
            StorageError::Provider(b"window replay was not started".into())
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicBool;

    #[test]
    fn a_failed_read_says_why_and_where() {
        let flag = AtomicBool::new(false);
        let stop = Stop::new(&flag, None);
        let error = |cause| ReadError {
            cause,
            system_errno: 4,
            file: 1,
            block: 2,
            slot: 3,
        };
        let failure = |text: &str| StorageError::Provider(text.into());
        for (cause, name) in [
            (ReadCause::Unknown, "unknown"),
            (ReadCause::Cancelled, "cancelled"),
            (ReadCause::Io, "I/O"),
            (ReadCause::Extent, "extent"),
            (ReadCause::Checksum, "checksum"),
            (ReadCause::Decompression, "decompression"),
            (ReadCause::Descriptor, "descriptor"),
            (ReadCause::Payload, "payload"),
            (ReadCause::Expired, "expired retention"),
        ] {
            let text = format!("dbengine {name} error (file 1, block 2, slot 3, errno 4)");
            assert_eq!(read(error(cause), &stop), failure(&text));
            let actual = cursor(CursorError::Read, Some(error(cause)), &stop);
            assert_eq!(actual, failure(&text));
        }
        let outside = cursor(CursorError::OutsideWindow, None, &stop);
        assert_eq!(outside, failure("window outside retained input"));
        let none = cursor(CursorError::NoReplay, None, &stop);
        assert_eq!(none, failure("window replay was not started"));
    }

    /// A read that gives up because of the stop did not fail.
    #[test]
    fn a_failed_read_wins_over_a_stop_at_the_same_time() {
        let flag = AtomicBool::new(true);
        let stop = Stop::new(&flag, None);
        assert!(stop.check().is_err());
        let error = |cause| ReadError {
            cause,
            system_errno: 4,
            file: 1,
            block: 2,
            slot: 3,
        };
        let stopped = StorageError::Interrupted(storage::Interrupted::Cancelled);
        assert_eq!(read(error(ReadCause::Cancelled), &stop), stopped);
        let failed = "dbengine I/O error (file 1, block 2, slot 3, errno 4)";
        let failed = StorageError::Provider(failed.into());
        assert_eq!(read(error(ReadCause::Io), &stop), failed);
    }
}
