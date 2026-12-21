// SPDX-License-Identifier: GPL-3.0-or-later
//! Entry points of the conformance helper programs (`src/bin`): thin calls into the live kernels and the test
//! vocabulary the helpers print. Nothing here is part of the product; the Agent build does not compile it.
use crate::{
    base::accounting::{AccountedVec, EngineAccounting},
    frontend::{Span, token::TokenKind},
    histogram::{HistogramError, NativeHistogramInfo, Span as BucketSpan},
    model::annotations::AnnotationBuilder,
    storage::Control,
};

impl TokenKind {
    /// The Go lexer's item name, for the frontend helper's token dump.
    pub const fn name(self) -> &'static str {
        match self {
            Self::EQL => "EQL",
            Self::BLANK => "BLANK",
            Self::COLON => "COLON",
            Self::COMMA => "COMMA",
            Self::COMMENT => "COMMENT",
            Self::DURATION => "DURATION",
            Self::EOF => "EOF",
            Self::ERROR => "ERROR",
            Self::IDENTIFIER => "IDENTIFIER",
            Self::LEFT_BRACE => "LEFT_BRACE",
            Self::LEFT_BRACKET => "LEFT_BRACKET",
            Self::LEFT_PAREN => "LEFT_PAREN",
            Self::OPEN_HIST => "OPEN_HIST",
            Self::CLOSE_HIST => "CLOSE_HIST",
            Self::METRIC_IDENTIFIER => "METRIC_IDENTIFIER",
            Self::NUMBER => "NUMBER",
            Self::RIGHT_BRACE => "RIGHT_BRACE",
            Self::RIGHT_BRACKET => "RIGHT_BRACKET",
            Self::RIGHT_PAREN => "RIGHT_PAREN",
            Self::SPACE => "SPACE",
            Self::STRING => "STRING",
            Self::TIMES => "TIMES",
            Self::SUM_DESC => "SUM_DESC",
            Self::COUNT_DESC => "COUNT_DESC",
            Self::SCHEMA_DESC => "SCHEMA_DESC",
            Self::OFFSET_DESC => "OFFSET_DESC",
            Self::NEGATIVE_OFFSET_DESC => "NEGATIVE_OFFSET_DESC",
            Self::BUCKETS_DESC => "BUCKETS_DESC",
            Self::NEGATIVE_BUCKETS_DESC => "NEGATIVE_BUCKETS_DESC",
            Self::ZERO_BUCKET_DESC => "ZERO_BUCKET_DESC",
            Self::ZERO_BUCKET_WIDTH_DESC => "ZERO_BUCKET_WIDTH_DESC",
            Self::CUSTOM_VALUES_DESC => "CUSTOM_VALUES_DESC",
            Self::COUNTER_RESET_HINT_DESC => "COUNTER_RESET_HINT_DESC",
            Self::ADD => "ADD",
            Self::DIV => "DIV",
            Self::EQLC => "EQLC",
            Self::EQL_REGEX => "EQL_REGEX",
            Self::GTE => "GTE",
            Self::GTR => "GTR",
            Self::TRIM_UPPER => "TRIM_UPPER",
            Self::TRIM_LOWER => "TRIM_LOWER",
            Self::LAND => "LAND",
            Self::LOR => "LOR",
            Self::LSS => "LSS",
            Self::LTE => "LTE",
            Self::LUNLESS => "LUNLESS",
            Self::MOD => "MOD",
            Self::MUL => "MUL",
            Self::NEQ => "NEQ",
            Self::NEQ_REGEX => "NEQ_REGEX",
            Self::POW => "POW",
            Self::SUB => "SUB",
            Self::AT => "AT",
            Self::ATAN2 => "ATAN2",
            Self::AVG => "AVG",
            Self::BOTTOMK => "BOTTOMK",
            Self::COUNT => "COUNT",
            Self::COUNT_VALUES => "COUNT_VALUES",
            Self::GROUP => "GROUP",
            Self::MAX => "MAX",
            Self::MIN => "MIN",
            Self::QUANTILE => "QUANTILE",
            Self::STDDEV => "STDDEV",
            Self::STDVAR => "STDVAR",
            Self::SUM => "SUM",
            Self::TOPK => "TOPK",
            Self::LIMITK => "LIMITK",
            Self::LIMIT_RATIO => "LIMIT_RATIO",
            Self::BOOL => "BOOL",
            Self::BY => "BY",
            Self::GROUP_LEFT => "GROUP_LEFT",
            Self::GROUP_RIGHT => "GROUP_RIGHT",
            Self::FILL => "FILL",
            Self::FILL_LEFT => "FILL_LEFT",
            Self::FILL_RIGHT => "FILL_RIGHT",
            Self::IGNORING => "IGNORING",
            Self::OFFSET => "OFFSET",
            Self::SMOOTHED => "SMOOTHED",
            Self::ANCHORED => "ANCHORED",
            Self::ON => "ON",
            Self::WITHOUT => "WITHOUT",
            Self::START => "START",
            Self::END => "END",
            Self::STEP => "STEP",
            Self::RANGE => "RANGE",
            Self::MAX_OF => "MAX_OF",
            Self::MIN_OF => "MIN_OF",
            Self::UNKNOWN_COUNTER_RESET => "UNKNOWN_COUNTER_RESET",
            Self::COUNTER_RESET => "COUNTER_RESET",
            Self::NOT_COUNTER_RESET => "NOT_COUNTER_RESET",
            Self::GAUGE_TYPE => "GAUGE_TYPE",
        }
    }
}

impl NativeHistogramInfo {
    /// The Go annotation constructor's name, for the kernel helper's output.
    pub fn identity(self) -> &'static str {
        match self {
            Self::QuantileNaNResult => "NativeHistogramQuantileNaNResultInfo",
            Self::QuantileNaNSkew => "NativeHistogramQuantileNaNSkewInfo",
            Self::FractionNaNs => "NativeHistogramFractionNaNsInfo",
        }
    }
}

/// The raw and positioned text the product's annotation builder makes for `info` at `start` of `query`.
pub fn native_histogram_annotation(
    info: NativeHistogramInfo,
    metric_name: &[u8],
    query: &[u8],
    start: isize,
) -> (Vec<u8>, Vec<u8>) {
    let engine = EngineAccounting::default();
    let account = engine.query();
    let mut builder = AnnotationBuilder::new(&account);
    // The builder reads the position as `span.start as isize`; a negative start wraps and back.
    let span = Span {
        start: start as usize,
        end: start as usize,
    };
    builder
        .add(
            info.annotation(),
            metric_name,
            span,
            query,
            &Control::default(),
            &account,
        )
        .expect("uncancelled annotation");
    let notes = builder.finish();
    let note = notes.iter().next().expect("one annotation");
    (note.raw_message.to_vec(), note.message.to_vec())
}

/// The live in-place reduction of one bucket layout to a coarser exponential schema.
pub fn reduce_float_in_place(
    spans: &mut Option<AccountedVec<BucketSpan>>,
    buckets: &mut Option<AccountedVec<f64>>,
    origin: i32,
    target: i32,
) -> Result<(), HistogramError> {
    crate::histogram::layout::reduce_float_in_place_with(
        spans,
        buckets,
        origin,
        target,
        crate::histogram::work::HistogramWork::default(),
    )
    .map_err(crate::histogram::work::HistogramEvaluationError::arithmetic)
}

/// Go's `sort.Sort` order through the live sort program, without control checks.
pub fn sort_by<T>(data: &mut [T], compare: impl Fn(&T, &T) -> std::cmp::Ordering) {
    crate::support::go_sort::sort_by_with(data, compare, || Ok::<_, std::convert::Infallible>(()))
        .unwrap_or_else(|error| match error {});
}
