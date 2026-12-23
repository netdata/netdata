// SPDX-License-Identifier: GPL-3.0-or-later
// Count labels follow pinned model/histogram/{float_histogram,generic}.go; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    histogram::work::HistogramWork,
    histogram::{Bucket, FloatHistogramRef},
    model::result::append_bytes_checked,
    plan::rules::EvaluationError,
};
use go_std::strconv::{FloatTextStyle, float_text};

fn number(output: &mut Vec<u8>, value: f64, account: &QueryAccounting) {
    append_bytes_checked(
        output,
        float_text(value, FloatTextStyle::Shortest).as_bytes(),
        account,
    )
}

fn bucket(output: &mut Vec<u8>, value: Bucket, account: &QueryAccounting) {
    append_bytes_checked(
        output,
        if value.lower_inclusive {
            b", ["
        } else {
            b", ("
        },
        account,
    );
    number(output, value.lower, account);
    append_bytes_checked(output, b",", account);
    number(output, value.upper, account);
    append_bytes_checked(
        output,
        if value.upper_inclusive { b"]:" } else { b"):" },
        account,
    );
    number(output, value.count, account)
}

pub(crate) fn append(
    output: &mut Vec<u8>,
    histogram: FloatHistogramRef<'_>,
    account: &QueryAccounting,
) -> Result<(), EvaluationError> {
    let work = HistogramWork::new(account);
    work.step(1);
    append_bytes_checked(output, b"{count:", account);
    number(output, histogram.count, account);
    append_bytes_checked(output, b", sum:", account);
    number(output, histogram.sum, account);
    let mut negative = histogram.bucket_iterator_with(false, 0.0, histogram.schema, work)?;
    let mut reversed = None;
    while negative.advance_with(work)? {
        let _ = negative.at_with(work)?;
        reversed = Some(negative.reverse_productive_prefix());
    }
    if let Some(mut reversed) = reversed {
        while reversed.advance_with(work) {
            let value = reversed.at_with(work)?;
            if value.count != 0.0 {
                bucket(output, value, account);
            }
        }
    }
    if histogram.zero_count != 0.0 {
        bucket(output, histogram.zero_bucket_with(work)?, account);
    }
    let mut positive = histogram.bucket_iterator_with(true, 0.0, histogram.schema, work)?;
    while positive.advance_with(work)? {
        let value = positive.at_with(work)?;
        if value.count != 0.0 {
            bucket(output, value, account);
        }
    }
    append_bytes_checked(output, b"}", account);
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    use crate::{
        base::accounting::EngineAccounting,
        histogram::{FloatHistogram, Span},
    };

    #[test]
    fn negative_text_uses_only_the_productive_prefix_and_unsigned_span_position() {
        for (length, counts) in [
            (3, vec![1.0, 0.0]),
            (1, vec![1.0, 5.0]),
            (u32::MAX, vec![1.0]),
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let histogram = FloatHistogram {
                count: 1.0,
                sum: 1.0,
                negative_spans: Some(vec![Span { offset: -1, length }]),
                negative_buckets: Some(counts),
                ..FloatHistogram::default()
            };
            let mut output = Vec::new();
            append(&mut output, histogram.as_ref(), &account).unwrap();
            assert_eq!(&*output, b"{count:1, sum:1, [-0.5,-0.25):1}");
        }
    }

    #[test]
    fn omitted_negative_buckets_are_skipped() {
        let engine = EngineAccounting::default();
        for length in [1024, 100_000] {
            let account = engine.query();
            let histogram = FloatHistogram {
                count: 1.0,
                sum: 1.0,
                negative_spans: Some(vec![Span { offset: -1, length }]),
                negative_buckets: Some(vec![0.0; length as usize]),
                ..FloatHistogram::default()
            };
            let mut output = Vec::new();
            append(&mut output, histogram.as_ref(), &account).unwrap();
            assert_eq!(&*output, b"{count:1, sum:1}");
        }
    }
}
