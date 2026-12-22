// SPDX-License-Identifier: GPL-3.0-or-later
//! Buffer changes of native histograms that poll the control between blocks of a long copy.
use std::ops::Range;

pub(crate) trait PolledCopy<T: Copy> {
    fn reserve_copy_with<E>(
        &mut self,
        additional: usize,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
    fn push_copy_with<E>(
        &mut self,
        value: T,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
    fn copy_within_with<E>(
        &mut self,
        source: Range<usize>,
        destination: usize,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
    fn insert_copy_with<E>(
        &mut self,
        index: usize,
        value: T,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
    fn remove_copy_range_with<E>(
        &mut self,
        start: usize,
        length: usize,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
    fn resize_copy_with<E>(
        &mut self,
        length: usize,
        value: T,
        poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E>;
}
impl<T: Copy> PolledCopy<T> for Vec<T> {
    fn reserve_copy_with<E>(
        &mut self,
        additional: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        poll(1)?;
        let required = self
            .len()
            .checked_add(additional)
            .expect("capacity overflow");
        if required > self.capacity() {
            let capacity = required.max(self.capacity().saturating_mul(2)).max(4);
            let mut replacement = Self::with_capacity(capacity);
            // Keep the source until the complete replacement is ready.
            for chunk in self.chunks(1024) {
                poll(chunk.len())?;
                replacement.extend_from_slice(chunk);
            }
            poll(1)?;
            *self = replacement;
        }
        poll(1)
    }

    fn push_copy_with<E>(
        &mut self,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        self.reserve_copy_with(1, &mut poll)?;
        self.push(value);
        poll(1)
    }

    fn copy_within_with<E>(
        &mut self,
        source: Range<usize>,
        destination: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(
            source.start <= source.end && source.end <= self.len(),
            "copy range out of bounds"
        );
        let length = source.end - source.start;
        assert!(
            destination <= self.len() && length <= self.len() - destination,
            "copy target out of bounds"
        );
        poll(1)?;
        if destination <= source.start {
            let mut copied = 0;
            while copied < length {
                let count = (length - copied).min(1024);
                poll(count)?;
                self.copy_within(
                    source.start + copied..source.start + copied + count,
                    destination + copied,
                );
                copied += count;
            }
        } else {
            let mut remaining = length;
            while remaining > 0 {
                let count = remaining.min(1024);
                let start = remaining - count;
                poll(count)?;
                self.copy_within(
                    source.start + start..source.start + remaining,
                    destination + start,
                );
                remaining = start;
            }
        }
        poll(1)
    }

    fn insert_copy_with<E>(
        &mut self,
        index: usize,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(index <= self.len(), "insertion index out of bounds");
        self.reserve_copy_with(1, &mut poll)?;
        let length = self.len();
        self.push(value);
        self.copy_within_with(index..length, index + 1, &mut poll)?;
        self[index] = value;
        poll(1)
    }

    fn remove_copy_range_with<E>(
        &mut self,
        start: usize,
        length: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(
            start <= self.len() && length <= self.len() - start,
            "removal range out of bounds"
        );
        self.copy_within_with(start + length..self.len(), start, &mut poll)?;
        self.truncate(self.len() - length);
        poll(1)
    }

    fn resize_copy_with<E>(
        &mut self,
        length: usize,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        self.reserve_copy_with(length.saturating_sub(self.len()), &mut poll)?;
        if length < self.len() {
            self.truncate(length);
        }
        while self.len() < length {
            let count = (length - self.len()).min(1024);
            poll(count)?;
            self.resize(self.len() + count, value);
        }
        poll(1)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn interrupted_growth_keeps_the_source() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let control = crate::storage::Control::default();
        let original: Vec<_> = (0..16_384u64).collect();
        let mut values = original.to_vec();
        let pointer = values.as_ptr();
        let result = crate::testing::test_storage::interrupt_during(&query, &control, || {
            values.reserve_copy_with(1, |units| {
                assert!(units <= 1024);
                control.check()?;
                query.work(units as u64);
                Ok::<_, crate::storage::Interrupted>(())
            })
        });
        assert_eq!(result, Err(crate::storage::Interrupted::Cancelled));
        assert_eq!(values.as_ptr(), pointer);
        assert_eq!(&values[..], &original);
    }

    #[test]
    fn checked_overlapping_moves_preserve_values_across_chunk_boundaries() {
        let original: Vec<_> = (0..8193u64).collect();
        for distance in [1, 1023, 1024, 1025] {
            for (source, destination) in [
                (0..original.len() - distance, distance),
                (distance..original.len(), 0),
            ] {
                let mut values = original.to_vec();
                values
                    .copy_within_with(source.clone(), destination, |units| {
                        assert!(units <= 1024);
                        Ok::<_, std::convert::Infallible>(())
                    })
                    .unwrap();
                let mut expected = original.clone();
                expected[destination..destination + source.len()]
                    .copy_from_slice(&original[source]);
                assert_eq!(&values[..], &expected);
            }
        }
    }
}
