// SPDX-License-Identifier: GPL-3.0-or-later
//! Entry points of the conformance helper programs (`src/bin`): thin calls into the live kernels and the test
//! vocabulary the helpers print. Nothing here is part of the product; the Agent build does not compile it.
use std::convert::Infallible;
use std::panic::{AssertUnwindSafe, catch_unwind};

use crate::{
    base::accounting::{AccountedVec, AllocationContext, EngineAccounting},
    base::shared::Strong,
    eval::execution::{
        CompileError, CompiledQuery, Engine, EngineOptions, ExecutionReport, PreciseQueryRequest,
        QueryRequest,
    },
    frontend::{
        Span,
        ast::{CompiledMatcher, ParserOptions},
        parser::{ParseOutput, parse_in},
        selector::Selector,
        token::TokenKind,
    },
    histogram::{
        AllFloatBucketIterator, Bucket, FloatBucketIterator, FloatHistogram, FloatHistogramRef,
        HistogramArithmetic, HistogramError, HistogramFunctionResult, NativeHistogramInfo,
        ReverseFloatBucketIterator, Span as BucketSpan, ZeroCount,
        counter::{custom_bounds_match_with, detect_reset_with, zero_count_for_threshold_with},
        functions::{histogram_fraction_with, histogram_quantile_with, histogram_stdvar_with},
        layout::{compact_float_pair_with, reduce_float_in_place_with},
        work::{HistogramEvaluationError, HistogramWork},
    },
    model::{annotations::AnnotationBuilder, result::CollectedResult},
    storage::{Control, Provider, StorageError},
    support::numerical::{modulo_with, pow_with, sqrt},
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
    reduce_float_in_place_with(spans, buckets, origin, target, inert())
        .map_err(HistogramEvaluationError::arithmetic)
}

/// Go's `sort.Sort` order through the live sort program, without control checks.
pub fn sort_by<T>(data: &mut [T], compare: impl Fn(&T, &T) -> std::cmp::Ordering) {
    crate::support::go_sort::sort_by_with(data, compare, || Ok::<_, std::convert::Infallible>(()))
        .unwrap_or_else(|error| match error {});
}

// Histogram kernels: each entry runs the live `_with` kernel with inert work.

/// Live work without control or allocation context.
fn inert() -> HistogramWork<'static> {
    HistogramWork::default()
}

fn compact_pair(
    buckets: &mut Option<AccountedVec<f64>>,
    spans: &mut Option<AccountedVec<BucketSpan>>,
    correction: Option<&mut Option<AccountedVec<f64>>>,
    max_empty: i64,
) {
    let result: Result<(), Infallible> =
        compact_float_pair_with(buckets, spans, correction, max_empty, None, |_| Ok(()));
    match result {
        Ok(()) => (),
        Err(never) => match never {},
    }
}

impl FloatHistogram {
    pub fn add(
        &mut self,
        other: FloatHistogramRef<'_>,
    ) -> Result<HistogramArithmetic, HistogramError> {
        self.add_or_sub_with(other, false, None, inert())
            .map_err(HistogramEvaluationError::arithmetic)
    }

    pub fn sub(
        &mut self,
        other: FloatHistogramRef<'_>,
    ) -> Result<HistogramArithmetic, HistogramError> {
        self.add_or_sub_with(other, true, None, inert())
            .map_err(HistogramEvaluationError::arithmetic)
    }

    pub fn kahan_add(
        &mut self,
        other: FloatHistogramRef<'_>,
        correction: &mut Option<Self>,
    ) -> Result<HistogramArithmetic, HistogramError> {
        self.kahan_add_with(other, correction, None, inert())
            .map_err(HistogramEvaluationError::arithmetic)
    }

    /// Compact paired counts; correction span headers follow the upstream helper's lifecycle.
    pub fn kahan_compact(&mut self, max_empty: i64, correction: &mut Self) {
        compact_pair(
            &mut self.positive_buckets,
            &mut self.positive_spans,
            Some(&mut correction.positive_buckets),
            max_empty,
        );
        compact_pair(
            &mut self.negative_buckets,
            &mut self.negative_spans,
            Some(&mut correction.negative_buckets),
            max_empty,
        );
    }

    pub fn compact(&mut self, max_empty_buckets: i64) {
        compact_pair(
            &mut self.positive_buckets,
            &mut self.positive_spans,
            None,
            max_empty_buckets,
        );
        compact_pair(
            &mut self.negative_buckets,
            &mut self.negative_spans,
            None,
            max_empty_buckets,
        );
    }

    pub fn detect_reset(&self, previous: FloatHistogramRef<'_>) -> bool {
        self.as_ref().detect_reset(previous)
    }

    pub fn zero_count_for_threshold(
        &self,
        threshold: f64,
        correction: Option<FloatHistogramRef<'_>>,
    ) -> ZeroCount {
        self.as_ref()
            .zero_count_for_threshold(threshold, correction)
    }

    pub fn bucket_iterator(
        &self,
        positive: bool,
        start: f64,
        target: i32,
    ) -> FloatBucketIterator<'_> {
        self.as_ref().bucket_iterator(positive, start, target)
    }

    pub fn reverse_bucket_iterator(&self, positive: bool) -> ReverseFloatBucketIterator<'_> {
        self.as_ref().reverse_bucket_iterator(positive)
    }

    pub fn all_bucket_iterator(&self, reverse: bool) -> AllFloatBucketIterator<'_> {
        self.as_ref().all_bucket_iterator(reverse)
    }

    pub fn zero_bucket(&self) -> Bucket {
        self.as_ref().zero_bucket()
    }

    pub fn copy_to_schema(&self, target: i32) -> Self {
        if target == self.schema {
            return self.copy();
        }
        self.as_ref().copy_to_schema(target)
    }

    /// Copy only the fields that upstream uses for this schema.
    pub fn copy(&self) -> Self {
        self.copy_with(None, inert()).expect("inert histogram work")
    }

    pub fn copy_to(&self, destination: &mut Self) {
        self.as_ref()
            .copy_fields_to_with(destination, None, inert())
            .expect("inert histogram work");
        destination.custom_values = if self.uses_custom_buckets() {
            self.custom_values
                .as_ref()
                .map(|values| values.clone_in(None))
        } else {
            None
        };
    }

    pub fn mul(&mut self, factor: f64) {
        let result: Result<(), Infallible> = self.mul_with(factor, || Ok(()));
        match result {
            Ok(()) => (),
            Err(never) => match never {},
        }
    }

    pub fn div(&mut self, divisor: f64) {
        let result: Result<(), Infallible> = self.div_with(divisor, || Ok(()));
        match result {
            Ok(()) => (),
            Err(never) => match never {},
        }
    }

    pub fn trim_buckets(&mut self, threshold: f64, upper_trim: bool) -> &mut Self {
        self.trim_buckets_with(threshold, upper_trim, None, inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }

    pub fn equals(&self, other: FloatHistogramRef<'_>) -> bool {
        self.as_ref().equals(other)
    }

    pub fn has_overflow(&self) -> bool {
        self.as_ref().has_overflow()
    }
}

impl<'a> FloatHistogramRef<'a> {
    pub fn detect_reset(self, previous: FloatHistogramRef<'_>) -> bool {
        detect_reset_with(self, previous, inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }

    pub fn zero_count_for_threshold(
        self,
        threshold: f64,
        correction: Option<FloatHistogramRef<'_>>,
    ) -> ZeroCount {
        zero_count_for_threshold_with(self, threshold, correction, inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }

    pub fn bucket_iterator(
        self,
        positive: bool,
        start: f64,
        target: i32,
    ) -> FloatBucketIterator<'a> {
        FloatBucketIterator::new(self, positive, start, target)
    }

    pub fn reverse_bucket_iterator(self, positive: bool) -> ReverseFloatBucketIterator<'a> {
        ReverseFloatBucketIterator::new(self, positive)
    }

    pub fn all_bucket_iterator(self, reverse: bool) -> AllFloatBucketIterator<'a> {
        AllFloatBucketIterator::new(self, reverse)
    }

    pub fn zero_bucket(self) -> Bucket {
        self.zero_bucket_with(inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }

    pub fn copy_to_schema(self, target: i32) -> FloatHistogram {
        self.copy_to_schema_with(target, None, inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }

    pub fn copy_to(self, destination: &mut FloatHistogram) {
        self.copy_to_with(destination, None, inert())
            .expect("inert histogram work");
    }

    pub fn to_owned(self) -> FloatHistogram {
        self.to_owned_in(None)
    }

    pub(crate) fn to_owned_in(self, context: Option<&AllocationContext>) -> FloatHistogram {
        self.to_owned_with(context, inert())
            .expect("inert histogram work")
    }

    pub fn equals(self, other: Self) -> bool {
        self.equals_with(other, inert())
            .expect("inert histogram work")
    }

    pub fn has_overflow(self) -> bool {
        self.has_overflow_with(inert())
            .expect("inert histogram work")
    }
}

#[cfg(feature = "fixtures")]
impl crate::histogram::IntegerHistogramRef<'_> {
    pub fn to_float_into(self, destination: &mut FloatHistogram) {
        self.to_float_into_with(destination, None, inert())
            .expect("inert histogram work");
    }
}

impl<'a> FloatBucketIterator<'a> {
    pub fn new(histogram: FloatHistogramRef<'a>, positive: bool, start: f64, target: i32) -> Self {
        Self::new_with(histogram, positive, start, target, inert())
            .unwrap_or_else(|error| panic!("{}", error.arithmetic()))
    }
}

impl<'a> ReverseFloatBucketIterator<'a> {
    pub fn new(histogram: FloatHistogramRef<'a>, positive: bool) -> Self {
        Self::new_with(histogram, positive, inert()).expect("inert histogram work")
    }
}

pub fn custom_bounds_match(left: Option<&[f64]>, right: Option<&[f64]>) -> bool {
    custom_bounds_match_with(left, right, inert()).expect("inert histogram work")
}

pub fn histogram_quantile(q: f64, h: FloatHistogramRef<'_>) -> HistogramFunctionResult {
    histogram_quantile_with(q, h, inert(), || Ok::<(), StorageError>(())).unwrap()
}

pub fn histogram_fraction(
    lower: f64,
    upper: f64,
    h: FloatHistogramRef<'_>,
) -> HistogramFunctionResult {
    histogram_fraction_with(lower, upper, h, inert(), || Ok::<(), StorageError>(())).unwrap()
}

pub fn histogram_stdvar(h: FloatHistogramRef<'_>) -> f64 {
    histogram_stdvar_with(h, inert(), || Ok::<(), StorageError>(())).unwrap()
}

pub fn histogram_stddev(h: FloatHistogramRef<'_>) -> f64 {
    sqrt(histogram_stdvar(h))
}

// Query entry points of the query helper.

impl Engine {
    pub fn compile(
        &self,
        source: &[u8],
        options: EngineOptions,
        control: &Control,
    ) -> Result<CompiledQuery, CompileError> {
        catch_unwind(AssertUnwindSafe(|| {
            let account = self.accounting.query();
            self.compile_accounted(source, options, control, &account)
        }))
        .unwrap_or(Err(CompileError::Internal))
    }
}

impl CompiledQuery {
    pub fn collect_reported<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        let account = self.execution_accounting();
        self.collect_reported_in(provider, request, control, &account)
    }

    pub fn collect_precise_reported<P: Provider>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        let account = self.execution_accounting();
        self.collect_precise_reported_in(provider, request, control, &account)
    }
}

// Frontend entry points of the frontend helper.

pub fn parse<C, E>(input: &[u8], options: ParserOptions, mut compile: C) -> ParseOutput
where
    C: FnMut(&[u8]) -> Result<Strong<dyn CompiledMatcher>, E>,
    E: Into<AccountedVec<u8>>,
{
    parse_in(input, options, |pattern| Ok(compile(pattern)), None, None).expect("inert parser")
}

impl Selector {
    pub fn compile(pattern: &[u8]) -> Result<Strong<dyn CompiledMatcher>, Vec<u8>> {
        Self::compile_in(pattern, None).map_err(AccountedVec::into_unobserved)
    }

    pub(crate) fn compile_in(
        pattern: &[u8],
        context: Option<&AllocationContext>,
    ) -> Result<Strong<dyn CompiledMatcher>, AccountedVec<u8>> {
        Self::compile_checked(pattern, context, None).expect("inert selector compile")
    }
}

// Numeric entry points of the kernel helper.

fn completed(result: Result<f64, Infallible>) -> f64 {
    match result {
        Ok(value) => value,
        Err(never) => match never {},
    }
}

pub fn modulo(left: f64, right: f64) -> f64 {
    completed(modulo_with(left, right, || Ok(())))
}

pub fn pow(left: f64, right: f64) -> f64 {
    completed(pow_with(left, right, || Ok(())))
}
