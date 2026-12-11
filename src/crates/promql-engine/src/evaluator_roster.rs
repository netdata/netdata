// SPDX-License-Identifier: GPL-3.0-or-later
//! Whole-query descriptors retain labels and ordinals, never raw sample timelines.
use crate::{
    accounting::{AccountedBox, AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    annotations::AnnotationBuilder,
    evaluator::EvaluationError,
    evaluator_order,
    frontend::ast::{Cardinality, Expr, NodeId, ParsedExpression, VectorMatching},
    label_hash,
    position_index::PositionIndex,
    query_preparation::Prepared,
    result::OwnedLabels,
    storage::{Control, InitialSample, Interrupted, LabelRef},
};

pub(crate) struct Descriptor {
    pub(crate) labels: OwnedLabels,
    pub(crate) ordinal: usize,
    pub(crate) hash: u64,
    pub(crate) drop_name: bool,
    pub(crate) first_order: usize,
    pub(crate) sources: std::ops::Range<usize>,
    pub(crate) kinds: u8,
    pub(crate) heads: HeadSummary,
}

impl Descriptor {
    // The low two bits are sample kinds. This metadata-only slot can produce neither kind.
    const UNAVAILABLE: u8 = 4;
    pub(crate) fn unavailable(ordinal: usize, account: &QueryAccounting) -> Self {
        Self {
            ordinal,
            labels: OwnedLabels::new(account, MemoryKind::Workspace),
            hash: 0,
            drop_name: false,
            first_order: ordinal,
            sources: 0..0,
            kinds: Self::UNAVAILABLE,
            heads: HeadSummary::default(),
        }
    }

    pub(crate) fn available(&self) -> bool {
        self.kinds != Self::UNAVAILABLE
    }
}

pub(crate) fn has_multiple(
    descriptors: &[Descriptor],
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, Interrupted> {
    has_multiple_observed(descriptors, control, account, |_| {})
}

fn has_multiple_observed(
    descriptors: &[Descriptor],
    control: &Control,
    account: &QueryAccounting,
    mut observe: impl FnMut(&Descriptor),
) -> Result<bool, Interrupted> {
    control.check()?;
    for descriptor in descriptors {
        control.check()?;
        account.work(1);
        observe(descriptor);
        if descriptor.heads.multiple() {
            control.check()?;
            return Ok(true);
        }
    }
    control.check()?;
    Ok(false)
}

#[derive(Clone, Copy, Default)]
pub(crate) struct PointCounts([u8; 2]);
impl PointCounts {
    pub(crate) fn push(&mut self, kind: u8) {
        let index = usize::from(kind == 2);
        self.0[index] = self.0[index].saturating_add(1).min(2);
    }
    fn merge(&mut self, other: Self) {
        for (count, value) in self.0.iter_mut().zip(other.0) {
            *count = count.saturating_add(value).min(2);
        }
    }
    pub(crate) fn repeated(self, kind: u8) -> bool {
        self.0[usize::from(kind == 2)] == 2
    }
}

pub(crate) struct MergeGuard {
    hashes: AccountedVec<u64>,
}
impl MergeGuard {
    pub(crate) fn new(
        mut hashes: AccountedVec<u64>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        evaluator_order::sort(&mut hashes, control, account, u64::cmp)?;
        let (mut position, mut end) = (0, 0);
        while position < hashes.len() {
            let hash = hashes[position];
            let start = position;
            while position < hashes.len() && hashes[position] == hash {
                control.check()?;
                account.work(1);
                position += 1;
            }
            if position - start > 1 {
                hashes[end] = hash;
                end += 1;
            }
        }
        hashes.truncate(end);
        Ok(Self { hashes })
    }
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn is_empty(&self) -> bool {
        self.hashes.is_empty()
    }
    pub(crate) fn checks(
        &self,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        let (mut left, mut right) = (0, self.hashes.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            match self.hashes[middle].cmp(&hash) {
                std::cmp::Ordering::Less => left = middle + 1,
                std::cmp::Ordering::Greater => right = middle,
                std::cmp::Ordering::Equal => return Ok(true),
            }
        }
        Ok(false)
    }
}

#[derive(Clone, Copy, Default)]
pub(crate) struct HeadSummary {
    times: [i64; 3],
    present: u8,
    sorted: bool,
}
impl HeadSummary {
    fn time(self, index: usize) -> Option<i64> {
        (self.present & (1 << index) != 0).then_some(self.times[index])
    }
    fn record(&mut self, index: usize, time_ms: i64) {
        self.times[index] = self.time(index).map_or(time_ms, |prior| prior.min(time_ms));
        self.present |= 1 << index;
    }
    pub(crate) fn note(&mut self, counts: PointCounts, time_ms: i64) {
        if counts.0[0] == 2 {
            self.record(0, time_ms);
        }
        if counts.0[1] == 2 {
            self.record(1, time_ms);
        }
        if counts.0[0] != 0 && counts.0[1] != 0 {
            self.record(2, time_ms);
        }
    }
    pub(crate) fn merge(&mut self, other: Self) {
        self.sorted |= other.sorted;
        for index in 0..3 {
            if let Some(time_ms) = other.time(index) {
                self.record(index, time_ms);
            }
        }
    }
    pub(crate) fn multiple(self) -> bool {
        self.present != 0
    }
    pub(crate) fn sorted(self) -> bool {
        self.sorted
    }
    pub(crate) fn inherit_order(&mut self, sorted: bool) {
        self.sorted = sorted;
    }
    pub(crate) fn repeated_kind(self) -> bool {
        self.present & 3 != 0
    }
    pub(crate) fn accepts(self, kind: u8, time_ms: i64) -> bool {
        if kind == 1 {
            return self.time(0).is_none_or(|duplicate| time_ms <= duplicate);
        }
        self.time(1).is_none_or(|duplicate| time_ms <= duplicate)
            && self.time(2).is_none_or(|collision| {
                self.time(0).is_some_and(|duplicate| duplicate < collision) || time_ms < collision
            })
    }
}

pub(crate) struct DescriptorIndex {
    entries: AccountedVec<(usize, usize)>,
}
impl DescriptorIndex {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            entries: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }
    pub(crate) fn find(
        &self,
        ordinal: usize,
        labels: &OwnedLabels,
        descriptors: &[Descriptor],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, Interrupted> {
        let (mut left, mut right) = (0, self.entries.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            if self.entries[middle].0 < ordinal {
                left = middle + 1;
            } else {
                right = middle;
            }
        }
        for &(prior, position) in &self.entries[left..] {
            control.check()?;
            account.work(1);
            if prior != ordinal {
                break;
            }
            if crate::binary_labels::same(&descriptors[position].labels, labels, control, account)?
            {
                return Ok(Some(position));
            }
        }
        Ok(None)
    }
    pub(crate) fn insert(
        &mut self,
        ordinal: usize,
        position: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let entry = (ordinal, position);
        let (mut left, mut right) = (0, self.entries.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            if self.entries[middle] < entry {
                left = middle + 1;
            } else {
                right = middle;
            }
        }
        let end = self.entries.len();
        self.entries.push(entry);
        // Preserve descriptor discovery order while making ordinal lookup independent of unrelated rows.
        for index in (left + 1..=end).rev() {
            control.check()?;
            account.work(1);
            self.entries.swap(index - 1, index);
        }
        Ok(())
    }
}

pub(crate) struct StepKinds {
    entries: AccountedVec<(u64, usize, PointCounts)>,
    unary_merge: bool,
}
impl StepKinds {
    pub(crate) fn new(unary_merge: bool, account: &QueryAccounting) -> Self {
        Self {
            entries: AccountedVec::new(account, MemoryKind::Workspace),
            unary_merge,
        }
    }
    pub(crate) fn clear(&mut self) {
        self.entries.clear();
    }
    pub(crate) fn push(&mut self, hash: u64, ordinal: usize, kind: u8) {
        let mut counts = PointCounts::default();
        counts.push(kind);
        self.entries
            .push((hash, if self.unary_merge { 0 } else { ordinal }, counts));
    }
    pub(crate) fn finish(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        evaluator_order::sort(&mut self.entries, control, account, |left, right| {
            (left.0, left.1).cmp(&(right.0, right.1))
        })?;
        let mut end = 0;
        for index in 0..self.entries.len() {
            control.check()?;
            account.work(1);
            let entry = self.entries[index];
            if end > 0 && (self.entries[end - 1].0, self.entries[end - 1].1) == (entry.0, entry.1) {
                self.entries[end - 1].2.merge(entry.2);
            } else {
                self.entries[end] = entry;
                end += 1;
            }
        }
        self.entries.truncate(end);
        Ok(())
    }
    pub(crate) fn counts(
        &self,
        descriptor: &Descriptor,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<PointCounts, Interrupted> {
        let key = (
            descriptor.hash,
            if self.unary_merge {
                0
            } else {
                descriptor.ordinal
            },
        );
        let (mut left, mut right) = (0, self.entries.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            let entry = self.entries[middle];
            match (entry.0, entry.1).cmp(&key) {
                std::cmp::Ordering::Less => left = middle + 1,
                std::cmp::Ordering::Greater => right = middle,
                std::cmp::Ordering::Equal => return Ok(entry.2),
            }
        }
        Ok(PointCounts::default())
    }
}

pub(crate) struct GroupDescriptor {
    pub(crate) hash: u64,
    pub(crate) labels: OwnedLabels,
    pub(crate) whole_drop_name: Option<bool>,
}
pub(crate) struct Projection<'a> {
    pub(crate) descriptors: &'a [Descriptor],
    pub(crate) bindings: &'a [(usize, usize)],
}

#[derive(Clone, Copy)]
pub(crate) struct ScalarShape {
    pub(crate) rows: i64,
    pub(crate) floats: i64,
    pub(crate) grid: crate::query_scopes::Grid,
}

#[derive(Default)]
enum SeriesProof {
    #[default]
    None,
    Scheduled(NodeId),
    SingletonGroup(NodeId),
    Group(AccountedBox<crate::aggregate_replay::Plan>),
}
impl SeriesProof {
    fn group_replay(&self) -> Option<&crate::aggregate_replay::Plan> {
        match self {
            Self::Group(plan) => Some(plan),
            _ => None,
        }
    }
    fn group_selector(&self) -> Option<NodeId> {
        match self {
            Self::SingletonGroup(selector) => Some(*selector),
            Self::Group(plan) => Some(plan.selector()),
            _ => None,
        }
    }
}

#[derive(Default)]
struct NodeRoster {
    sample_units: u64,
    primary_statistics: bool,
    proof: SeriesProof,
    output: Option<AccountedVec<Descriptor>>,
    sources: Option<AccountedVec<usize>>,
    groups: Option<AccountedVec<GroupDescriptor>>,
    annotations: Option<AnnotationBuilder>,
    projection: Option<AccountedVec<(usize, usize)>>,
    binary: Option<AccountedBox<crate::vector_matching::Plan>>,
    histogram: Option<AccountedBox<crate::histogram_call::Plan>>,
    info: Option<AccountedBox<crate::info::Plan>>,
    count: Option<AccountedBox<crate::count_values::Plan>>,
    selection: Option<AccountedBox<crate::topk::Plan>>,
    quantile: Option<AccountedBox<crate::quantile_aggregate::Plan>>,
    sorting: Option<AccountedBox<crate::vector_sort::Plan>>,
    clock_initial: Option<AccountedVec<InitialSample>>,
    merge_guard: Option<MergeGuard>,
    scalar: Option<AccountedBox<ScalarShape>>,
    producer: Option<crate::matrix_heads::Clock>,
    matrix: Option<AccountedBox<crate::matrix_heads::Shape>>,
}
pub(crate) struct Rosters {
    nodes: AccountedVec<NodeRoster>,
    result_node: Option<NodeId>,
    published_samples: u64,
}
impl Rosters {
    pub(crate) fn set_result_node(&mut self, node: NodeId) {
        self.result_node = Some(node);
    }
    pub(crate) fn sample_units(&self, node: NodeId) -> u64 {
        self.nodes[node.0].sample_units
    }
    pub(crate) fn set_statistics_role(&mut self, node: NodeId, primary: bool) {
        self.nodes[node.0].primary_statistics = primary;
    }
    pub(crate) fn publishes_statistics(&self, node: NodeId) -> bool {
        self.nodes[node.0].primary_statistics
    }
    pub(crate) fn published_samples(&self) -> u64 {
        self.published_samples
    }
    pub(crate) fn finish_statistics(
        &mut self,
        node: NodeId,
        units: u64,
        children: u64,
        account: &QueryAccounting,
    ) {
        self.nodes[node.0].sample_units = units;
        if self.publishes_statistics(node) {
            // A completed parent replaces the contributions its children already published.
            self.published_samples = self
                .published_samples
                .checked_sub(children)
                .and_then(|remaining| remaining.checked_add(units))
                .unwrap_or_else(|| {
                    account.statistics_overflow();
                    u64::MAX
                });
            account.queryable_samples(self.published_samples);
        }
    }
    pub(crate) fn scheduled_selector(&self, node: NodeId) -> Option<NodeId> {
        match &self.nodes[node.0].proof {
            SeriesProof::Scheduled(selector) => Some(*selector),
            _ => None,
        }
    }
    pub(crate) fn certify_schedule(&mut self, node: NodeId, selector: NodeId) {
        debug_assert!(matches!(
            self.nodes[node.0].proof,
            SeriesProof::None | SeriesProof::Scheduled(_)
        ));
        self.nodes[node.0].proof = SeriesProof::Scheduled(selector);
    }
    pub(crate) fn prepare_matrix(
        &mut self,
        node: NodeId,
        clock: crate::matrix_heads::Clock,
        copied: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        self.nodes[node.0].producer = Some(clock);
        if copied && let Some(output) = &mut self.nodes[node.0].output {
            for descriptor in output.iter_mut() {
                control.check()?;
                account.work(1);
                // Invariant duplication appends on the outer clock, even after an inner sort.
                descriptor.heads.inherit_order(false);
            }
        }
        if clock.grid.forward_without_wrap() {
            return Ok(());
        }
        let mut rows = AccountedVec::new(account, MemoryKind::Workspace);
        for descriptor in self.descriptors(node) {
            control.check()?;
            account.work(1);
            rows.push(crate::matrix_heads::Row {
                ordinal: descriptor.ordinal,
                kinds: descriptor.kinds,
                sorted: descriptor.heads.sorted(),
            });
        }
        self.nodes[node.0].matrix = Some(AccountedBox::new(
            crate::matrix_heads::Shape { clock, rows },
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
        Ok(())
    }

    pub(crate) fn matrix(&self, node: NodeId) -> Option<&crate::matrix_heads::Shape> {
        self.nodes[node.0].matrix.as_deref()
    }

    pub(crate) fn producer_clock(&self, node: NodeId) -> Option<crate::matrix_heads::Clock> {
        self.nodes[node.0].producer
    }

    pub(crate) fn replay_grid_matches(
        &self,
        node: NodeId,
        header: crate::result::OutputHeader,
        prepared: &Prepared,
    ) -> bool {
        let grid = crate::query_scopes::Grid::from(header);
        self.producer_clock(node)
            .is_some_and(|clock| clock.grid == grid)
            && crate::query_scopes::Grid::from(prepared.source_header(node, header)) == grid
            && crate::query_scopes::Grid::from(prepared.scope_header(node, header)) == grid
    }

    pub(crate) fn prepare_scalar(
        &mut self,
        node: NodeId,
        shape: ScalarShape,
        account: &QueryAccounting,
    ) {
        self.nodes[node.0].scalar = Some(AccountedBox::new(
            shape,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
    }

    pub(crate) fn scalar(&self, node: NodeId) -> Option<ScalarShape> {
        self.nodes[node.0].scalar.as_deref().copied()
    }

    pub(crate) fn prepare_aggregate_parameter(
        &mut self,
        node: NodeId,
        operator: crate::frontend::token::TokenKind,
        parameters: crate::topk::Parameters,
        account: &QueryAccounting,
    ) {
        if operator == crate::frontend::token::TokenKind::QUANTILE {
            self.nodes[node.0].quantile = Some(AccountedBox::new(
                crate::quantile_aggregate::Plan::new(parameters, account),
                &AllocationContext::new(account, MemoryKind::Workspace),
            ));
            return;
        }
        self.nodes[node.0].selection = Some(AccountedBox::new(
            crate::topk::Plan::new(operator, parameters, account),
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
    }
    pub(crate) fn prepare_selection(
        &mut self,
        node: NodeId,
        child: NodeId,
        expression: &crate::frontend::ast::ParsedExpression,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let rows = if self.nodes[child.0].sources.is_some() {
            self.projection_input(child, control, account)?
        } else {
            self.take_output(child)
                .unwrap_or_else(|| AccountedVec::new(account, MemoryKind::Workspace))
        };
        self.nodes[node.0]
            .selection
            .as_deref_mut()
            .expect("prepared selection parameter")
            .prepare_rows(rows, expression, node, control, account)
    }
    pub(crate) fn selection(&self, node: NodeId) -> Option<&crate::topk::Plan> {
        self.nodes[node.0].selection.as_deref()
    }
    pub(crate) fn prepare_quantile(
        &mut self,
        node: NodeId,
        child: NodeId,
        expression: &crate::frontend::ast::ParsedExpression,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let rows = self.projection_input(child, control, account)?;
        let groups = self.nodes[node.0]
            .quantile
            .as_deref_mut()
            .expect("prepared quantile parameter")
            .prepare_rows(rows, expression, node, control, account)?;
        self.nodes[node.0].groups = Some(groups);
        Ok(())
    }
    pub(crate) fn quantile(&self, node: NodeId) -> Option<&crate::quantile_aggregate::Plan> {
        self.nodes[node.0].quantile.as_deref()
    }
    pub(crate) fn finish_selection_projection(
        &mut self,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let roster = &mut self.nodes[node.0];
        if let (Some(plan), Some(descriptors), Some(sources)) = (
            roster.selection.as_deref_mut(),
            roster.output.as_deref(),
            roster.sources.as_deref(),
        ) {
            plan.project(descriptors, sources, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn prepare_sort(
        &mut self,
        node: NodeId,
        child: NodeId,
        context: (
            &crate::frontend::ast::ParsedExpression,
            &crate::query_preparation::Prepared,
        ),
        singleton: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let rows = self.projection_input(child, control, account)?;
        let (expression, prepared) = context;
        self.nodes[node.0].sorting = Some(AccountedBox::new(
            crate::vector_sort::Plan::new(
                rows, expression, prepared, node, singleton, control, account,
            )?,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
        Ok(())
    }
    pub(crate) fn sorting(&self, node: NodeId) -> Option<&crate::vector_sort::Plan> {
        self.nodes[node.0].sorting.as_deref()
    }
    pub(crate) fn finish_sort_projection(
        &mut self,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let roster = &mut self.nodes[node.0];
        if let (Some(plan), Some(descriptors), Some(sources)) = (
            roster.sorting.as_deref_mut(),
            roster.output.as_deref(),
            roster.sources.as_deref(),
        ) {
            plan.project(descriptors, sources, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn prepare_merge_guard(
        &mut self,
        node: NodeId,
        hashes: AccountedVec<u64>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        self.nodes[node.0].merge_guard = Some(MergeGuard::new(hashes, control, account)?);
        Ok(())
    }
    pub(crate) fn checks_merge(
        &self,
        node: NodeId,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        self.nodes[node.0]
            .merge_guard
            .as_ref()
            .map_or(Ok(false), |guard| guard.checks(hash, control, account))
    }
    pub(crate) fn prepare_count(
        &mut self,
        node: NodeId,
        plan: crate::count_values::Plan,
        account: &QueryAccounting,
    ) {
        self.nodes[node.0].count = Some(AccountedBox::new(
            plan,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
    }
    pub(crate) fn count(&self, node: NodeId) -> Option<&crate::count_values::Plan> {
        self.nodes[node.0].count.as_deref()
    }
    pub(crate) fn finish_count_cache(&mut self, node: NodeId, cache: crate::count_values::Cache) {
        self.nodes[node.0]
            .count
            .as_deref_mut()
            .expect("count_values plan")
            .finish(cache);
    }
    pub(crate) fn finish_count_projection(
        &mut self,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let roster = &mut self.nodes[node.0];
        if let (Some(plan), Some(descriptors), Some(sources)) = (
            roster.count.as_deref_mut(),
            roster.output.as_deref(),
            roster.sources.as_deref(),
        ) {
            plan.project(descriptors, sources, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn prepare_clock(
        &mut self,
        selector: NodeId,
        failures: AccountedVec<InitialSample>,
    ) {
        self.nodes[selector.0].clock_initial = Some(failures);
    }
    pub(crate) fn clock_initial(&self, selector: NodeId, ordinal: usize) -> Option<&InitialSample> {
        self.nodes[selector.0].clock_initial.as_ref()?.get(ordinal)
    }
    pub(crate) fn prepare_info(
        &mut self,
        node: NodeId,
        plan: crate::info::Plan,
        account: &QueryAccounting,
    ) {
        self.nodes[node.0].info = Some(AccountedBox::new(
            plan,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
    }
    pub(crate) fn info(&self, node: NodeId) -> Option<&crate::info::Plan> {
        self.nodes[node.0].info.as_deref()
    }
    pub(crate) fn finish_info_cache(&mut self, node: NodeId, cache: crate::info::Cache) {
        self.nodes[node.0]
            .info
            .as_deref_mut()
            .expect("INFO plan")
            .finish(cache);
    }
    pub(crate) fn prepare_histogram(
        &mut self,
        node: NodeId,
        child: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let rows = self.projection_input(child, control, account)?;
        self.nodes[node.0].histogram = Some(AccountedBox::new(
            crate::histogram_call::Plan::new(rows, control, account)?,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
        Ok(())
    }
    pub(crate) fn histogram(&self, node: NodeId) -> Option<&crate::histogram_call::Plan> {
        self.nodes[node.0].histogram.as_deref()
    }
    pub(crate) fn finish_histogram_cache(
        &mut self,
        node: NodeId,
        cache: crate::histogram_call::Cache,
    ) {
        self.nodes[node.0]
            .histogram
            .as_deref_mut()
            .expect("histogram plan")
            .finish(cache);
    }
    pub(crate) fn certify_histogram_streaming(
        &mut self,
        node: NodeId,
        expression: &ParsedExpression,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let roster = &mut self.nodes[node.0];
        let (Some(plan), Some(rows), Some(sources)) =
            (&mut roster.histogram, &roster.output, &roster.sources)
        else {
            return Ok(());
        };
        control.check()?;
        if prepared.flags().invariants[node.0] || prepared.flags().boundaries[node.0] {
            return Ok(());
        }
        let Expr::Call {
            function: Some(function),
            arguments,
            ..
        } = &expression.arena[node].expression
        else {
            return Ok(());
        };
        let Some(function) = crate::histogram_call::Function::parse(function.name) else {
            return Ok(());
        };
        if matches!(function, crate::histogram_call::Function::Quantiles) {
            return Ok(());
        }
        for argument in &arguments[..function.vector_argument()] {
            control.check()?;
            account.work(1);
            let argument = prepared
                .preprocessing
                .child(expression, node, *argument, control, account)?;
            if !matches!(expression.arena[argument].expression, Expr::Number { .. }) {
                return Ok(());
            }
        }
        plan.certify_ordered_streaming(rows, sources, control, account)
    }
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn prepare_binary(
        &mut self,
        node: NodeId,
        children: [NodeId; 2],
        matching: &VectorMatching,
        mut set_discovery: bool,
        mut pair_discovery: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if set_discovery || pair_discovery {
            // Ordered copies lose their source ranges, so inspect aliases before copying.
            for child in children {
                let Some(rows) = &self.nodes[child.0].output else {
                    set_discovery = false;
                    pair_discovery = false;
                    break;
                };
                if !crate::scheduled_expression::unique_rows(rows, control, account)? {
                    set_discovery = false;
                    pair_discovery = false;
                    break;
                }
            }
        }
        let left = self.projection_input(children[0], control, account)?;
        let right = self.projection_input(children[1], control, account)?;
        let mut plan = crate::vector_matching::Plan::new(left, right, matching, control, account)?;
        if set_discovery {
            plan.certify_set_discovery(control, account)?;
        } else if pair_discovery {
            plan.prepare_pair_discovery(control, account)?;
        }
        self.nodes[node.0].binary = Some(AccountedBox::new(
            plan,
            &AllocationContext::new(account, MemoryKind::Workspace),
        ));
        Ok(())
    }
    pub(crate) fn binary(&self, node: NodeId) -> Option<&crate::vector_matching::Plan> {
        self.nodes[node.0].binary.as_deref()
    }
    pub(crate) fn clear_replay_progress(
        &self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        for roster in &*self.nodes {
            control.check()?;
            account.work(1);
            if let Some(plan) = &roster.binary {
                plan.clear_discovery();
            }
            if let Some(plan) = &roster.sorting {
                plan.clear_emission();
            }
            if let Some(plan) = &roster.selection {
                plan.clear_emission();
            }
            if let Some(plan) = roster.proof.group_replay() {
                plan.clear();
            }
        }
        control.check()?;
        Ok(())
    }
    pub(crate) fn certify_binary_replay(
        &mut self,
        node: NodeId,
        cardinality: Cardinality,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let roster = &mut self.nodes[node.0];
        let (Some(rows), Some(sources), Some(plan)) =
            (&roster.output, &roster.sources, &mut roster.binary)
        else {
            return Ok(());
        };
        if rows.len() < 2 || !crate::scheduled_expression::unique_rows(rows, control, account)? {
            return Ok(());
        }
        for row in &**rows {
            control.check()?;
            account.work(1);
            if row.kinds != 1 || row.sources.len() != 1 {
                return Ok(());
            }
        }
        plan.certify_replay(sources, cardinality, control, account)
    }
    pub(crate) fn certify_binary_prefix(
        &mut self,
        node: NodeId,
        cardinality: Cardinality,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        // The candidate retains eligibility from before operand ownership moved.
        if !self
            .binary(node)
            .is_some_and(|plan| plan.has_pair_candidate())
        {
            return Ok(());
        }
        self.certify_binary_replay(node, cardinality, control, account)?;
        if let Some(plan) = self.nodes[node.0].binary.as_deref_mut() {
            plan.certify_pair_discovery(cardinality, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn discard_pair_candidate(&mut self, node: NodeId) {
        if let Some(plan) = self.nodes[node.0].binary.as_deref_mut() {
            plan.discard_pair_candidate();
        }
    }

    pub(crate) fn certify_ordered_emit(
        &mut self,
        node: NodeId,
        selector: NodeId,
        catalog_len: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if self.scheduled_selector(selector) != Some(selector) {
            return Ok(());
        }
        let roster = &mut self.nodes[node.0];
        if let (Some(rows), Some(sources), Some(plan)) =
            (&roster.output, &roster.sources, &mut roster.sorting)
        {
            plan.certify_emit(rows, sources, catalog_len, control, account)?;
        } else if let (Some(rows), Some(sources), Some(plan)) =
            (&roster.output, &roster.sources, &mut roster.selection)
        {
            plan.certify_emit(rows, sources, catalog_len, control, account)?;
        }
        Ok(())
    }
    pub(crate) fn finish_binary_cache(
        &mut self,
        node: NodeId,
        cache: crate::vector_matching::Cache,
    ) {
        self.nodes[node.0]
            .binary
            .as_deref_mut()
            .expect("binary plan")
            .cache = cache;
    }
    pub(crate) fn new(
        account: &QueryAccounting,
        nodes: usize,
        control: &Control,
    ) -> Result<Self, Interrupted> {
        let mut values = AccountedVec::new(account, MemoryKind::Workspace);
        for _ in 0..nodes {
            control.check()?;
            account.work(1);
            values.push(NodeRoster::default());
        }
        control.check()?;
        Ok(Self {
            nodes: values,
            result_node: None,
            published_samples: 0,
        })
    }
    pub(crate) fn take_output(&mut self, node: NodeId) -> Option<AccountedVec<Descriptor>> {
        self.nodes[node.0].output.take()
    }
    pub(crate) fn release_output(&mut self, node: NodeId) {
        if self.nodes[node.0].sources.is_none() {
            self.nodes[node.0].output = None;
        }
    }
    pub(crate) fn descriptors(&self, node: NodeId) -> &[Descriptor] {
        self.nodes[node.0].output.as_deref().unwrap_or(&[])
    }
    pub(crate) fn output(
        &mut self,
        node: NodeId,
        descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        self.output_observed(node, descriptors, control, account, |_| {})
            .map(|_| ())
    }

    pub(crate) fn output_observing_float_kinds(
        &mut self,
        node: NodeId,
        descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        let mut all_float = true;
        let multiple = self.output_observed(node, descriptors, control, account, |descriptor| {
            all_float &= descriptor.kinds == 1;
        })?;
        // An early multiplicity return leaves an unobserved suffix.
        Ok(!multiple && all_float)
    }

    fn output_observed(
        &mut self,
        node: NodeId,
        mut descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
        observe: impl FnMut(&Descriptor),
    ) -> Result<bool, Interrupted> {
        // Production identities are unique here; identity-changing operators use ordered output.
        let _sort_phase =
            (self.result_node == Some(node)).then(|| account.phase(crate::statistics::Phase::Sort));
        evaluator_order::sort(&mut descriptors, control, account, |left, right| {
            left.ordinal.cmp(&right.ordinal)
        })?;
        let multiple = has_multiple_observed(&descriptors, control, account, observe)?;
        if multiple {
            let mut sources = AccountedVec::new(account, MemoryKind::Workspace);
            for descriptor in descriptors.iter_mut() {
                control.check()?;
                account.work(1);
                descriptor.sources = sources.len()..sources.len() + 1;
                sources.push(descriptor.ordinal);
            }
            self.nodes[node.0].sources = Some(sources);
        }
        control.check()?;
        self.nodes[node.0].output = Some(descriptors);
        Ok(multiple)
    }
    pub(crate) fn has_merged_unary(
        &self,
        node: NodeId,
        descriptors: &[Descriptor],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        let mut identities = AccountedVec::new(account, MemoryKind::Workspace);
        for descriptor in descriptors {
            control.check()?;
            account.work(1);
            if self.checks_merge(node, descriptor.hash, control, account)? {
                identities.push((descriptor.hash, descriptor.ordinal));
            }
        }
        // The prepared guard excludes unrelated rows; actual output still decides whether a merge occurred.
        evaluator_order::sort(&mut identities, control, account, <(u64, usize)>::cmp)?;
        for pair in identities.windows(2) {
            control.check()?;
            account.work(1);
            if pair[0].0 == pair[1].0 && pair[0].1 != pair[1].1 {
                control.check()?;
                return Ok(true);
            }
        }
        control.check()?;
        Ok(false)
    }
    pub(crate) fn ordered(&self, node: NodeId) -> Option<(&[Descriptor], &[usize])> {
        let roster = &self.nodes[node.0];
        Some((roster.output.as_deref()?, roster.sources.as_deref()?))
    }
    pub(crate) fn selection_output(
        &mut self,
        node: NodeId,
        mut descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let mut sources = AccountedVec::new(account, MemoryKind::Workspace);
        for (ordinal, descriptor) in descriptors.iter_mut().enumerate() {
            control.check()?;
            account.work(1);
            descriptor.sources = sources.len()..sources.len() + 1;
            sources.push(descriptor.ordinal);
            descriptor.ordinal = ordinal;
        }
        self.nodes[node.0].output = Some(descriptors);
        self.nodes[node.0].sources = Some(sources);
        Ok(())
    }
    pub(crate) fn ordered_output(
        &mut self,
        node: NodeId,
        descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        self.assemble_output(node, descriptors, false, control, account)
    }
    fn assemble_output(
        &mut self,
        node: NodeId,
        mut descriptors: AccountedVec<Descriptor>,
        sort_collisions: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let _sort_phase =
            (self.result_node == Some(node)).then(|| account.phase(crate::statistics::Phase::Sort));
        evaluator_order::sort(&mut descriptors, control, account, |left, right| {
            left.hash
                .cmp(&right.hash)
                .then_with(|| left.first_order.cmp(&right.first_order))
        })?;
        let mut output = AccountedVec::<Descriptor>::new(account, MemoryKind::Workspace);
        let mut sources = AccountedVec::<usize>::new(account, MemoryKind::Workspace);
        for mut descriptor in descriptors {
            control.check()?;
            account.work(1);
            if let Some(previous) = output.last_mut()
                && previous.hash == descriptor.hash
            {
                previous.kinds |= descriptor.kinds;
                previous.heads.merge(descriptor.heads);
                if sort_collisions {
                    previous.heads.inherit_order(true);
                }
                if !evaluator_order::contains(
                    &sources[previous.sources.clone()],
                    &descriptor.ordinal,
                    control,
                    account,
                )? {
                    sources.push(descriptor.ordinal);
                    previous.sources.end = sources.len();
                }
            } else {
                descriptor.sources = sources.len()..sources.len() + 1;
                sources.push(descriptor.ordinal);
                output.push(descriptor);
            }
        }
        evaluator_order::sort_by_with(&mut output, Some(control), Some(account), |left, right| {
            left.labels.compare_checked(&right.labels, account, control)
        })?;
        for (ordinal, descriptor) in output.iter_mut().enumerate() {
            control.check()?;
            account.work(1);
            descriptor.ordinal = ordinal;
        }
        self.nodes[node.0].output = Some(output);
        self.nodes[node.0].sources = Some(sources);
        Ok(())
    }
    pub(crate) fn merged_output(
        &mut self,
        node: NodeId,
        descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        self.assemble_output(node, descriptors, true, control, account)
    }
    pub(crate) fn projection_input(
        &mut self,
        child: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<Descriptor>, Interrupted> {
        if self.nodes[child.0].sources.is_none() {
            return Ok(self
                .take_output(child)
                .unwrap_or_else(|| AccountedVec::new(account, MemoryKind::Workspace)));
        }
        let mut output = AccountedVec::new(account, MemoryKind::Workspace);
        for descriptor in self.descriptors(child) {
            control.check()?;
            account.work(1);
            output.push(Descriptor {
                labels: descriptor
                    .labels
                    .copy_checked(account, MemoryKind::Workspace, control)?,
                ordinal: descriptor.ordinal,
                hash: descriptor.hash,
                drop_name: descriptor.drop_name,
                first_order: descriptor.first_order,
                sources: 0..0,
                kinds: descriptor.kinds,
                heads: descriptor.heads,
            });
        }
        Ok(output)
    }
    pub(crate) fn projection_output(
        &mut self,
        node: NodeId,
        mut descriptors: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let mut hashes = AccountedVec::new(account, MemoryKind::Workspace);
        for descriptor in &*descriptors {
            control.check()?;
            account.work(1);
            hashes.push(descriptor.hash);
        }
        self.prepare_merge_guard(node, hashes, control, account)?;
        // Check hashes in place; unique matrices recover their original child order.
        evaluator_order::sort(&mut descriptors, control, account, |left, right| {
            left.hash
                .cmp(&right.hash)
                .then_with(|| left.first_order.cmp(&right.first_order))
        })?;
        let mut duplicates = false;
        for pair in descriptors.windows(2) {
            control.check()?;
            account.work(1);
            duplicates |= pair[0].hash == pair[1].hash;
        }
        if duplicates {
            self.merged_output(node, descriptors, control, account)?;
        } else {
            evaluator_order::sort(&mut descriptors, control, account, |left, right| {
                left.first_order.cmp(&right.first_order)
            })?;
            let mut sources = AccountedVec::new(account, MemoryKind::Workspace);
            for (ordinal, descriptor) in descriptors.iter_mut().enumerate() {
                control.check()?;
                account.work(1);
                descriptor.sources = sources.len()..sources.len() + 1;
                sources.push(descriptor.ordinal);
                descriptor.ordinal = ordinal;
            }
            self.nodes[node.0].output = Some(descriptors);
            self.nodes[node.0].sources = Some(sources);
        }
        let mut bindings = AccountedVec::new(account, MemoryKind::Workspace);
        let (descriptors, sources) = self.ordered(node).expect("projected roster");
        for (position, descriptor) in descriptors.iter().enumerate() {
            for source in &sources[descriptor.sources.clone()] {
                control.check()?;
                account.work(1);
                bindings.push((*source, position));
            }
        }
        evaluator_order::sort(&mut bindings, control, account, |left, right| {
            left.0.cmp(&right.0)
        })?;
        self.nodes[node.0].projection = Some(bindings);
        Ok(())
    }
    pub(crate) fn projection(&self, node: NodeId) -> Option<Projection<'_>> {
        let roster = &self.nodes[node.0];
        Some(Projection {
            descriptors: roster.output.as_deref()?,
            bindings: roster.projection.as_deref()?,
        })
    }
    pub(crate) fn projection_collisions(
        &mut self,
        node: NodeId,
        kinds: &[PointCounts],
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let descriptors = self.nodes[node.0]
            .output
            .as_deref_mut()
            .expect("projected roster");
        assert_eq!(descriptors.len(), kinds.len());
        for (descriptor, kind) in descriptors.iter_mut().zip(kinds) {
            control.check()?;
            account.work(1);
            descriptor.heads.note(*kind, time_ms);
        }
        Ok(())
    }
    pub(crate) fn groups(&self, node: NodeId) -> Option<&[GroupDescriptor]> {
        self.nodes[node.0].groups.as_deref()
    }
    pub(crate) fn group_replay(&self, node: NodeId) -> Option<&crate::aggregate_replay::Plan> {
        self.nodes[node.0].proof.group_replay()
    }
    pub(crate) fn group_selector(&self, node: NodeId) -> Option<NodeId> {
        self.nodes[node.0].proof.group_selector()
    }
    pub(crate) fn allow_group_interval(&mut self, node: NodeId) {
        if let SeriesProof::Group(plan) = &mut self.nodes[node.0].proof {
            plan.allow_interval();
        }
    }
    pub(crate) fn finish_group_flags(
        &mut self,
        node: NodeId,
        descriptors: &[Descriptor],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if let Some(groups) = &mut self.nodes[node.0].groups {
            for descriptor in descriptors {
                control.check()?;
                account.work(1);
                groups[descriptor.ordinal].whole_drop_name = Some(descriptor.drop_name);
            }
        }
        Ok(())
    }
    pub(crate) fn take_annotations(&mut self, node: NodeId) -> Option<AnnotationBuilder> {
        self.nodes[node.0].annotations.take()
    }
    pub(crate) fn annotations(&mut self, node: NodeId, annotations: AnnotationBuilder) {
        self.nodes[node.0].annotations = Some(annotations);
    }
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn prepare_groups(
        &mut self,
        node: NodeId,
        child: NodeId,
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        replay_selector: Option<NodeId>,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<(), Interrupted> {
        let mut groups = AccountedVec::<GroupDescriptor>::new(account, MemoryKind::Workspace);
        let mut index = PositionIndex::new(account);
        let mut replay = replay_selector.map(|selector| {
            crate::aggregate_replay::Builder::new(
                selector,
                without || grouping.is_some_and(|names| !names.is_empty()),
                account,
            )
        });
        if self.nodes[child.0].sources.is_some() {
            for descriptor in self.nodes[child.0].output.as_deref().unwrap_or(&[]) {
                control.check()?;
                account.work(1);
                let key =
                    PreparedGroupKey::new(&descriptor.labels, grouping, without, control, account)?;
                let hash = key.hash;
                let position = if let Some(position) = index.find(
                    hash,
                    |position| Ok(groups[position].hash == hash),
                    control,
                    account,
                )? {
                    position
                } else {
                    let position = groups.len();
                    groups.push(GroupDescriptor {
                        hash,
                        labels: key.into_owned(control, account)?,
                        whole_drop_name: None,
                    });
                    index.insert_new(
                        hash,
                        position,
                        |prior| Ok(groups[prior].hash),
                        control,
                        account,
                    )?;
                    position
                };
                if let Some(replay) = &mut replay {
                    replay.record(position, descriptor.ordinal, control, account)?;
                }
            }
        } else if let Some(mut descriptors) = self.take_output(child) {
            for left in 0..descriptors.len() / 2 {
                control.check()?;
                account.work(1);
                let right = descriptors.len() - 1 - left;
                descriptors.swap(left, right);
            }
            while let Some(mut descriptor) = descriptors.pop() {
                control.check()?;
                account.work(1);
                group_key(&mut descriptor.labels, grouping, without, control, account)?;
                let hash = if !without && grouping.is_none_or(|names| names.is_empty()) {
                    0
                } else {
                    label_hash::grouping(&descriptor.labels, control, account)?
                };
                let position = if let Some(position) = index.find(
                    hash,
                    |position| Ok(groups[position].hash == hash),
                    control,
                    account,
                )? {
                    position
                } else {
                    let position = groups.len();
                    groups.push(GroupDescriptor {
                        hash,
                        labels: descriptor.labels,
                        whole_drop_name: None,
                    });
                    index.insert_new(
                        hash,
                        position,
                        |prior| Ok(groups[prior].hash),
                        control,
                        account,
                    )?;
                    position
                };
                if let Some(replay) = &mut replay {
                    replay.record(position, descriptor.ordinal, control, account)?;
                }
            }
        }
        if let Some(replay) = replay {
            let plan = replay.finish(groups.len(), control, account)?;
            debug_assert!(!matches!(
                self.nodes[node.0].proof,
                SeriesProof::Scheduled(_)
            ));
            // A singleton keeps selector provenance but cannot filter its members.
            self.nodes[node.0].proof = match groups.len() {
                0 => SeriesProof::None,
                1 => SeriesProof::SingletonGroup(plan.selector()),
                _ => SeriesProof::Group(AccountedBox::new(
                    plan,
                    &AllocationContext::new(account, MemoryKind::Workspace),
                )),
            };
        }
        self.nodes[node.0].groups = Some(groups);
        Ok(())
    }
}
pub(crate) fn projection_index(
    bindings: &[(usize, usize)],
    ordinal: usize,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<usize>, Interrupted> {
    let (mut left, mut right) = (0, bindings.len());
    while left < right {
        control.check()?;
        account.work(1);
        let middle = left + (right - left) / 2;
        match bindings[middle].0.cmp(&ordinal) {
            std::cmp::Ordering::Less => left = middle + 1,
            std::cmp::Ordering::Greater => right = middle,
            std::cmp::Ordering::Equal => return Ok(Some(bindings[middle].1)),
        }
    }
    Ok(None)
}
pub(crate) fn group_key(
    labels: &mut OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), Interrupted> {
    labels.retain_labels_checked(account, control, |label| {
        crate::binary_labels::keep_name(&label.name, grouping, without, control, account)
    })
}

pub(crate) fn copy_group_key(
    labels: &OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<OwnedLabels, Interrupted> {
    let result =
        labels.copy_filtered_checked(account, MemoryKind::Workspace, control, |label| {
            crate::binary_labels::keep_name(&label.name, grouping, without, control, account)
        })?;
    control.check()?;
    Ok(result)
}

pub(crate) fn group_hash(
    labels: &OwnedLabels,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, Interrupted> {
    group_hash_with(
        labels.0.iter().map(|label| LabelRef {
            name: &label.name,
            value: &label.value,
        }),
        grouping,
        without,
        control,
        account,
        |_| {},
    )
}

pub(crate) fn group_hash_refs(
    labels: &[LabelRef<'_>],
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, Interrupted> {
    group_hash_with(
        labels.iter().copied(),
        grouping,
        without,
        control,
        account,
        |_| {},
    )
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
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        if source.0.len() > u64::BITS as usize {
            // Keep the original walk rather than retaining an unbounded selection map.
            return Self::copied(source, grouping, without, control, account);
        }
        let (mut bits, mut bit) = (0u64, 1u64);
        let hash = group_hash_with(
            source.0.iter().map(|label| LabelRef {
                name: &label.name,
                value: &label.value,
            }),
            grouping,
            without,
            control,
            account,
            |keep| {
                if keep {
                    bits |= bit;
                }
                bit <<= 1;
            },
        )?;
        Ok(Self {
            hash,
            labels: PreparedGroupLabels::Selected { source, bits },
        })
    }

    pub(crate) fn copied(
        source: &'a OwnedLabels,
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        let labels = copy_group_key(source, grouping, without, control, account)?;
        let hash = if !without && grouping.is_none_or(|names| names.is_empty()) {
            0
        } else {
            label_hash::grouping(&labels, control, account)?
        };
        Ok(Self {
            hash,
            labels: PreparedGroupLabels::Copied(labels),
        })
    }

    pub(crate) fn hash(&self) -> u64 {
        self.hash
    }

    pub(crate) fn into_owned(
        self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<OwnedLabels, Interrupted> {
        match self.labels {
            PreparedGroupLabels::Copied(labels) => Ok(labels),
            PreparedGroupLabels::Selected { source, mut bits } => {
                let labels = source.copy_filtered_checked(
                    account,
                    MemoryKind::Workspace,
                    control,
                    |_| {
                        let keep = bits & 1 != 0;
                        bits >>= 1;
                        Ok(keep)
                    },
                )?;
                control.check()?;
                Ok(labels)
            }
        }
    }
}

fn group_hash_with<'a>(
    labels: impl Iterator<Item = LabelRef<'a>>,
    grouping: Option<&[AccountedVec<u8>]>,
    without: bool,
    control: &Control,
    account: &QueryAccounting,
    mut selected: impl FnMut(bool),
) -> Result<u64, Interrupted> {
    control.check()?;
    if !without && grouping.is_none_or(|names| names.is_empty()) {
        return Ok(0);
    }
    label_hash::grouping_filtered(labels, control, account, |label| {
        let keep =
            crate::binary_labels::keep_name(label.name, grouping, without, control, account)?;
        selected(keep);
        Ok(keep)
    })
}

pub(crate) fn group_position<T>(
    groups: &[T],
    hash: u64,
    hash_of: impl Fn(&T) -> u64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<usize>, Interrupted> {
    control.check()?;
    for (index, group) in groups.iter().enumerate() {
        control.check()?;
        account.work(1);
        if hash_of(group) == hash {
            return Ok(Some(index));
        }
    }
    control.check()?;
    Ok(None)
}

#[cfg(test)]
mod tests {
    fn observed_filter_rows(
        kinds: &[u8],
        multiple: Option<usize>,
        account: &QueryAccounting,
    ) -> AccountedVec<Descriptor> {
        let mut rows = AccountedVec::new(account, MemoryKind::Workspace);
        for (index, &kind) in kinds.iter().enumerate() {
            let mut labels = OwnedLabels::new(account, MemoryKind::Workspace);
            labels.push(
                b"id",
                index.to_string().as_bytes(),
                account,
                MemoryKind::Workspace,
            );
            let mut heads = HeadSummary::default();
            if multiple == Some(index) {
                let mut counts = PointCounts::default();
                counts.push(1);
                counts.push(1);
                heads.note(counts, 7);
            }
            rows.push(Descriptor {
                labels,
                ordinal: kinds.len() - index - 1,
                hash: index as u64,
                drop_name: true,
                first_order: index,
                sources: 0..0,
                kinds: kind,
                heads,
            });
        }
        rows
    }

    #[test]
    fn observed_float_output_preserves_ordinary_scans_and_publication() {
        for kinds in [
            vec![],
            vec![1],
            vec![1, 1, 1, 1],
            vec![2, 1, 1, 1],
            vec![1, 2, 1, 1],
            vec![1, 1, 1, 2],
            vec![0],
            vec![3],
            vec![255],
        ] {
            for multiple in std::iter::once(None).chain((0..kinds.len()).map(Some)) {
                let mut observations = Vec::new();
                for observing in [false, true] {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let rows = observed_filter_rows(&kinds, multiple, &account);
                    let before = account.snapshot().work;
                    let ordinary = has_multiple(&rows, &control, &account).unwrap();
                    let work = account.snapshot().work - before;
                    let before = account.snapshot().work;
                    let mut visited = 0;
                    let observed =
                        has_multiple_observed(&rows, &control, &account, |_| visited += 1).unwrap();
                    assert_eq!(observed, ordinary);
                    assert_eq!(account.snapshot().work - before, work);
                    assert_eq!(visited, multiple.map_or(kinds.len(), |index| index + 1));
                    let mut roster = Rosters::new(&account, 1, &control).unwrap();
                    roster.set_result_node(NodeId(0));
                    if observing {
                        let proof = roster
                            .output_observing_float_kinds(NodeId(0), rows, &control, &account)
                            .unwrap();
                        assert_eq!(
                            proof,
                            multiple.is_none() && kinds.iter().all(|&kind| kind == 1)
                        );
                    } else {
                        roster.output(NodeId(0), rows, &control, &account).unwrap();
                    }
                    let metadata: Vec<_> = roster
                        .descriptors(NodeId(0))
                        .iter()
                        .map(|row| {
                            (
                                row.ordinal,
                                row.hash,
                                row.first_order,
                                row.kinds,
                                row.drop_name,
                                row.sources.clone(),
                                row.heads.multiple(),
                                row.labels.0[0].value.to_vec(),
                            )
                        })
                        .collect();
                    let sources = roster.nodes[0].sources.as_ref().map(|s| s.to_vec());
                    let snapshot = account.snapshot();
                    observations.push((metadata, sources, snapshot.work, snapshot.memory));
                    drop(roster);
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
                assert_eq!(observations[0], observations[1]);
            }
        }
    }

    #[test]
    fn observed_float_output_keeps_every_charged_interruption_boundary() {
        for kinds in [vec![], vec![1, 1, 1, 1], vec![1, 1, 1, 2], vec![3, 1, 1, 1]] {
            for multiple in std::iter::once(None).chain((0..kinds.len()).map(Some)) {
                let mut outcomes = Vec::new();
                for observing in [false, true] {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut roster = Rosters::new(&account, 1, &control).unwrap();
                    let rows = observed_filter_rows(&kinds, multiple, &account);
                    let before = account.snapshot().work;
                    if observing {
                        roster
                            .output_observing_float_kinds(NodeId(0), rows, &control, &account)
                            .unwrap();
                    } else {
                        roster.output(NodeId(0), rows, &control, &account).unwrap();
                    }
                    let work = account.snapshot().work - before;
                    drop(roster);
                    let mut observed_work = Vec::new();
                    for at in 0..=work {
                        let control = Control::default();
                        let mut roster = Rosters::new(&account, 1, &control).unwrap();
                        let rows = observed_filter_rows(&kinds, multiple, &account);
                        if at == 0 {
                            control.cancellation.cancel();
                        }
                        let before = account.snapshot().work;
                        let result = crate::test_storage::interrupt_after_work(
                            &account,
                            &control,
                            at.max(1),
                            || {
                                if observing {
                                    roster
                                        .output_observing_float_kinds(
                                            NodeId(0),
                                            rows,
                                            &control,
                                            &account,
                                        )
                                        .map(|_| ())
                                } else {
                                    roster.output(NodeId(0), rows, &control, &account)
                                }
                            },
                        );
                        assert_eq!(result, Err(Interrupted::Cancelled));
                        assert!(roster.nodes[0].output.is_none());
                        observed_work.push(account.snapshot().work - before);
                        drop(roster);
                        account.snapshot().assert_memory_released();
                    }
                    outcomes.push((work, observed_work));
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
                assert_eq!(outcomes[0], outcomes[1]);
            }
        }
    }

    #[test]
    fn set_discovery_checks_original_aliases_and_descriptor_presence() {
        for (case, pair) in (0..4).flat_map(|case| [false, true].map(|pair| (case, pair))) {
            let engine = crate::accounting::EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut rosters = Rosters::new(&account, 3, &control).unwrap();
            for side in 0..2 {
                let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
                let count = if side == 0 && case >= 2 { 0 } else { 2 };
                for position in 0..count {
                    let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
                    labels.push(
                        b"id",
                        format!("{side}-{position}").as_bytes(),
                        &account,
                        MemoryKind::Workspace,
                    );
                    let hash = label_hash::full(&labels, &control, &account).unwrap();
                    rows.push(Descriptor {
                        labels,
                        ordinal: position,
                        hash,
                        drop_name: false,
                        first_order: position,
                        sources: position..position + 1,
                        kinds: 1,
                        heads: HeadSummary::default(),
                    });
                }
                let mut sources = AccountedVec::new(&account, MemoryKind::Workspace);
                for position in 0..count {
                    sources.push(position + 30);
                }
                if side == 0 && case == 1 {
                    rows[0].sources = 0..2;
                }
                rosters.nodes[side].output = Some(rows);
                rosters.nodes[side].sources = Some(sources);
            }
            if case == 3 {
                rosters.nodes[0].output = None;
            }
            rosters
                .prepare_binary(
                    NodeId(2),
                    [NodeId(0), NodeId(1)],
                    &VectorMatching::default(),
                    !pair,
                    pair,
                    &control,
                    &account,
                )
                .unwrap();
            let plan = rosters.binary(NodeId(2)).unwrap();
            assert_eq!(
                if pair {
                    plan.has_pair_candidate()
                } else {
                    plan.has_set_discovery()
                },
                case == 0 || case == 2,
                "case {case} pair{pair}"
            );
            assert!(
                plan.sides
                    .iter()
                    .flat_map(|side| side.rows.iter())
                    .all(|row| row.sources.is_empty())
            );
            drop(rosters);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn unary_metadata_detection_observes_cancellation_and_avoids_all_pairs() {
        let engine = crate::accounting::EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut rosters = Rosters::new(&account, 1, &control).unwrap();
        let mut descriptors = AccountedVec::new(&account, MemoryKind::Workspace);
        let mut hashes = AccountedVec::new(&account, MemoryKind::Workspace);
        for ordinal in 0..10_000 {
            let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
            labels.push(
                b"id",
                ordinal.to_string().as_bytes(),
                &account,
                MemoryKind::Workspace,
            );
            let hash = label_hash::full(&labels, &control, &account).unwrap();
            hashes.push(hash);
            descriptors.push(Descriptor {
                labels,
                ordinal,
                hash,
                drop_name: false,
                first_order: ordinal,
                sources: 0..0,
                kinds: 1,
                heads: HeadSummary::default(),
            });
        }
        rosters
            .prepare_merge_guard(NodeId(0), hashes, &control, &account)
            .unwrap();
        let before = account.snapshot().work;
        let result = crate::test_storage::interrupt_during(&account, &control, || {
            rosters.has_merged_unary(NodeId(0), &descriptors, &control, &account)
        });
        assert_eq!(result, Err(Interrupted::Cancelled));
        assert!(
            account.snapshot().work - before < 20_000,
            "distinct projected hashes must avoid the all-pairs scan"
        );
        drop((descriptors, rosters));
        account.snapshot().assert_memory_released();
    }

    use super::*;
    use crate::accounting::EngineAccounting;
    use std::collections::VecDeque;

    fn group_preparation_input(
        count: usize,
        width: usize,
        ignored: usize,
        unique: bool,
        retained: bool,
        account: &QueryAccounting,
        control: &Control,
    ) -> Rosters {
        let mut rosters = Rosters::new(account, 2, control).unwrap();
        let mut rows = AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..count {
            let mut labels = OwnedLabels::new(account, MemoryKind::Workspace);
            labels.push(b"__name__", b"m", account, MemoryKind::Workspace);
            labels.push(
                b"id",
                index.to_string().as_bytes(),
                account,
                MemoryKind::Workspace,
            );
            labels.push(
                b"job",
                format!(
                    "{}:{:06}",
                    "x".repeat(width),
                    if unique { index } else { 0 }
                )
                .as_bytes(),
                account,
                MemoryKind::Workspace,
            );
            for field in 0..ignored {
                labels.push(
                    format!("tag{field:03}").as_bytes(),
                    &[b'z'; 64],
                    account,
                    MemoryKind::Workspace,
                );
            }
            let hash = label_hash::full(&labels, control, account).unwrap();
            rows.push(Descriptor {
                labels,
                ordinal: 100 + 3 * (count - 1 - index),
                hash,
                drop_name: false,
                first_order: index,
                sources: 0..0,
                kinds: 1,
                heads: HeadSummary::default(),
            });
        }
        if retained {
            rosters
                .projection_output(NodeId(0), rows, control, account)
                .unwrap();
            assert!(rosters.nodes[0].sources.is_some());
            assert!(
                rosters.nodes[0]
                    .sources
                    .as_ref()
                    .unwrap()
                    .iter()
                    .all(|ordinal| *ordinal >= 100)
            );
        } else {
            rosters.output(NodeId(0), rows, control, account).unwrap();
            assert!(rosters.nodes[0].sources.is_none());
        }
        rosters
    }

    fn group_preparation_replay_key() -> crate::vector_matching::ReplayKey {
        crate::vector_matching::ReplayKey::new(
            crate::evaluator::EvaluationOptions {
                time_ms: 1000,
                start_ms: 1000,
                end_ms: 3000,
                step_ms: 1000,
                lookback_ms: 300000,
                start_timestamps: false,
                delayed_name_removal: false,
            },
            0,
            300000000000,
            crate::storage::TimeBounds {
                start_ms: 0,
                end_ms: 3000,
            },
        )
    }

    #[test]
    fn group_preparation_selection_word_preserves_raw_boundaries_and_original_fallback() {
        let mut controls = 0;
        let mut last_field = None;
        for count in [0, 1, 63, 64, 65, 128] {
            for shape in 0..7 {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
                for field in 0..count {
                    let name = format!("f{field:03}");
                    let value: &[u8] = if field % 3 == 0 { b"" } else { b"x\xffy" };
                    source.push(name.as_bytes(), value, &account, MemoryKind::Workspace);
                }
                let chosen: Vec<_> = match shape {
                    0 | 1 => vec![],
                    2 => vec![b"missing".to_vec()],
                    3 | 4 => (0..count)
                        .filter(|field| field % 2 == 0)
                        .map(|field| format!("f{field:03}").into_bytes())
                        .collect(),
                    5 => vec![b"f063".to_vec()],
                    _ => (0..count)
                        .filter(|field| *field != 63)
                        .map(|field| format!("f{field:03}").into_bytes())
                        .collect(),
                };
                let names: Vec<_> = chosen
                    .iter()
                    .map(|bytes| {
                        let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                        name.extend_from_slice(bytes);
                        name
                    })
                    .collect();
                let grouping = (shape != 0).then_some(names.as_slice());
                let without = matches!(shape, 4 | 6);
                let expected: Vec<_> = (0..count)
                    .filter(|field| match shape {
                        0..=2 => false,
                        3 => field % 2 == 0,
                        4 => field % 2 != 0,
                        _ => *field == 63,
                    })
                    .map(|field| {
                        (
                            format!("f{field:03}").into_bytes(),
                            if field % 3 == 0 {
                                vec![]
                            } else {
                                b"x\xffy".to_vec()
                            },
                        )
                    })
                    .collect();
                let before_original = account.snapshot();
                let original =
                    copy_group_key(&source, grouping, without, &control, &account).unwrap();
                let hash = if !without && grouping.is_none_or(|names| names.is_empty()) {
                    0
                } else {
                    label_hash::grouping(&original, &control, &account).unwrap()
                };
                let after_original = account.snapshot();
                let raw = |labels: &OwnedLabels| {
                    labels
                        .0
                        .iter()
                        .map(|label| (label.name.to_vec(), label.value.to_vec()))
                        .collect::<Vec<_>>()
                };
                assert_eq!(raw(&original), expected, "{count}/{shape}");
                drop(original);
                let before = account.snapshot();
                let key =
                    PreparedGroupKey::new(&source, grouping, without, &control, &account).unwrap();
                assert_eq!(key.hash, hash, "{count}/{shape}");
                if count <= 64 {
                    let PreparedGroupLabels::Selected {
                        source: borrowed,
                        bits,
                    } = &key.labels
                    else {
                        panic!("bounded input must use the selection word");
                    };
                    assert!(std::ptr::eq(*borrowed, &source));
                    assert_eq!(account.snapshot().memory, before.memory);
                    if count == 64 && shape == 5 {
                        assert_eq!(*bits, 1u64 << 63);
                    }
                } else {
                    assert!(matches!(&key.labels, PreparedGroupLabels::Copied(_)));
                }
                let copied = key.into_owned(&control, &account).unwrap();
                let after = account.snapshot();
                assert_eq!(raw(&copied), expected, "{count}/{shape}");
                assert_eq!(source.0.len(), count);
                for (old, new) in after_original.memory.iter().zip(&after.memory) {
                    assert!(!old.overflowed && !new.overflowed);
                }
                let workspace = MemoryKind::Workspace as usize;
                assert_eq!(
                    after.memory[workspace].acquired - before.memory[workspace].acquired,
                    after_original.memory[workspace].acquired
                        - before_original.memory[workspace].acquired,
                    "miss acquisition must preserve the raw-count hint: {count}/{shape}"
                );
                if count > 64 {
                    assert_eq!(
                        after.work - before.work,
                        after_original.work - before_original.work,
                        "large-field fallback work must remain original: {count}/{shape}"
                    );
                }
                if count >= 64 && shape == 5 {
                    assert_eq!(expected, vec![(b"f063".to_vec(), vec![])]);
                    if let Some(prior) = last_field {
                        assert_eq!(hash, prior);
                    }
                    last_field = Some(hash);
                }
                drop((copied, source, names));
                account.snapshot().assert_memory_released();
                drop(account);
                engine.snapshot().assert_memory_released();
                controls += 1;
            }
        }
        for retained in [false, true] {
            for fields in [63, 64, 65, 128] {
                for unique in [false, true] {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut rosters = group_preparation_input(
                        8,
                        16,
                        fields - 3,
                        unique,
                        retained,
                        &account,
                        &control,
                    );
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    name.extend_from_slice(b"job");
                    let expected: Vec<_> = rosters
                        .descriptors(NodeId(0))
                        .iter()
                        .map(|descriptor| {
                            (descriptor.labels.0[2].value.to_vec(), descriptor.ordinal)
                        })
                        .collect();
                    rosters
                        .prepare_groups(
                            NodeId(1),
                            NodeId(0),
                            Some(std::slice::from_ref(&name)),
                            false,
                            Some(NodeId(0)),
                            &account,
                            &control,
                        )
                        .unwrap();
                    let groups = rosters.groups(NodeId(1)).unwrap();
                    assert_eq!(groups.len(), if unique { 8 } else { 1 });
                    for (position, group) in groups.iter().enumerate() {
                        assert_eq!(group.labels.0.len(), 1);
                        assert_eq!(&*group.labels.0[0].name, b"job");
                        assert_eq!(group.labels.0[0].value.to_vec(), expected[position].0);
                    }
                    assert_eq!(rosters.nodes[0].output.is_some(), retained);
                    assert_eq!(rosters.group_selector(NodeId(1)), Some(NodeId(0)));
                    if unique {
                        let plan = rosters.group_replay(NodeId(1)).unwrap();
                        let key = group_preparation_replay_key();
                        plan.complete(key, &control, &account).unwrap();
                        for (position, (_, member)) in expected.iter().enumerate() {
                            assert!(
                                plan.activate(
                                    crate::evaluator::RowFilter::One(position),
                                    key,
                                    &control,
                                    &account
                                )
                                .unwrap()
                            );
                            let mut actual = Vec::new();
                            plan.visit_members(&control, &account, |ordinal| {
                                actual.push(ordinal);
                                Ok(())
                            })
                            .unwrap();
                            assert_eq!(actual, vec![*member]);
                        }
                    }
                    drop((rosters, name));
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                    controls += 1;
                }
            }
        }
        assert_eq!(controls, 58);
        eprintln!(
            "group-preparation-word controls={controls} key-size={} key-align={} labels-size={} labels-align={}",
            std::mem::size_of::<PreparedGroupKey<'static>>(),
            std::mem::align_of::<PreparedGroupKey<'static>>(),
            std::mem::size_of::<PreparedGroupLabels<'static>>(),
            std::mem::align_of::<PreparedGroupLabels<'static>>()
        );
    }

    #[test]
    fn group_preparation_copies_only_first_keys_after_complete_constructor_controls() {
        let mut costs = Vec::new();
        for retained in [false, true] {
            for count in [1, 32] {
                for unique in [false, true] {
                    for width in [16, 4096] {
                        for ignored in [0, 32] {
                            for replay in [false, true] {
                                let engine = EngineAccounting::default();
                                let account = engine.query();
                                let control = Control::default();
                                let mut rosters = group_preparation_input(
                                    count, width, ignored, unique, retained, &account, &control,
                                );
                                let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                                name.extend_from_slice(b"job");
                                let mut expected = Vec::<(u64, Vec<u8>, Vec<usize>)>::new();
                                for descriptor in rosters.descriptors(NodeId(0)) {
                                    let job = descriptor
                                        .labels
                                        .0
                                        .iter()
                                        .find(|label| &*label.name == b"job")
                                        .unwrap();
                                    let mut encoded = b"job\xff".to_vec();
                                    encoded.extend_from_slice(&job.value);
                                    encoded.push(255);
                                    let hash =
                                        label_hash::bytes(&encoded, &control, &account).unwrap();
                                    if let Some(group) =
                                        expected.iter_mut().find(|group| group.0 == hash)
                                    {
                                        group.2.push(descriptor.ordinal);
                                    } else {
                                        expected.push((
                                            hash,
                                            job.value.to_vec(),
                                            vec![descriptor.ordinal],
                                        ));
                                    }
                                }
                                assert_eq!(expected.len(), if unique { count } else { 1 });
                                let before = account.snapshot();
                                rosters
                                    .prepare_groups(
                                        NodeId(1),
                                        NodeId(0),
                                        Some(std::slice::from_ref(&name)),
                                        false,
                                        replay.then_some(NodeId(0)),
                                        &account,
                                        &control,
                                    )
                                    .unwrap();
                                let after = account.snapshot();
                                let acquired = after.memory[MemoryKind::Workspace as usize]
                                    .acquired
                                    - before.memory[MemoryKind::Workspace as usize].acquired;
                                let work = after.work - before.work;
                                let groups = rosters.groups(NodeId(1)).unwrap();
                                assert_eq!(groups.len(), expected.len());
                                for (actual, (hash, value, _)) in groups.iter().zip(&expected) {
                                    assert_eq!(actual.hash, *hash);
                                    assert_eq!(actual.labels.0.len(), 1);
                                    assert_eq!(&*actual.labels.0[0].name, b"job");
                                    assert_eq!(&*actual.labels.0[0].value, value);
                                    assert!(actual.whole_drop_name.is_none());
                                }
                                assert_eq!(rosters.nodes[0].output.is_some(), retained);
                                if retained {
                                    assert_eq!(rosters.descriptors(NodeId(0)).len(), count);
                                    assert!(rosters.descriptors(NodeId(0)).iter().all(
                                        |descriptor| { descriptor.labels.0.len() == ignored + 3 }
                                    ));
                                }
                                assert_eq!(
                                    rosters.group_selector(NodeId(1)),
                                    replay.then_some(NodeId(0))
                                );
                                if replay && expected.len() > 1 {
                                    let plan = rosters.group_replay(NodeId(1)).unwrap();
                                    let key = group_preparation_replay_key();
                                    plan.complete(key, &control, &account).unwrap();
                                    for (position, (_, _, members)) in
                                        expected.iter_mut().enumerate()
                                    {
                                        members.sort_unstable();
                                        members.dedup();
                                        assert!(
                                            plan.activate(
                                                crate::evaluator::RowFilter::One(position),
                                                key,
                                                &control,
                                                &account,
                                            )
                                            .unwrap()
                                        );
                                        let mut actual = Vec::new();
                                        plan.visit_members(&control, &account, |ordinal| {
                                            actual.push(ordinal);
                                            Ok(())
                                        })
                                        .unwrap();
                                        assert_eq!(&actual, members);
                                    }
                                } else {
                                    assert!(rosters.group_replay(NodeId(1)).is_none());
                                }
                                costs.push((
                                    retained, count, unique, width, ignored, replay, acquired,
                                ));
                                eprintln!(
                                    "group-preparation retained={retained} count={count} unique={unique} width={width} ignored={ignored} replay={replay} acquired={acquired} work={work}"
                                );
                                drop((rosters, name));
                                account.snapshot().assert_memory_released();
                                drop(account);
                                engine.snapshot().assert_memory_released();
                            }
                        }
                    }
                }
            }
        }
        assert_eq!(costs.len(), 64);
        eprintln!("complete group-preparation constructor controls:64");
        for retained in [false, true] {
            for ignored in [0, 32] {
                for replay in [false, true] {
                    let growth = |count, width| {
                        costs
                            .iter()
                            .find(|row| {
                                (row.0, row.1, row.2, row.3, row.4, row.5)
                                    == (retained, count, false, width, ignored, replay)
                            })
                            .unwrap()
                            .6
                    };
                    assert_eq!(
                        growth(32, 4096) - growth(32, 16),
                        growth(1, 4096) - growth(1, 16),
                        "preparation acquisition must copy selected width only for first keys: retained={retained} ignored={ignored} replay={replay}"
                    );
                }
            }
        }
    }

    #[test]
    fn group_preparation_preserves_first_raw_keys_and_plural_hit_contributors() {
        let mut complete = 0;
        let mut plural_hits = 0;
        for retained in [false, true] {
            for reversed in [false, true] {
                for case in 0..8 {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut rosters = Rosters::new(&account, 2, &control).unwrap();
                    let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
                    for position in 0..7 {
                        let index = if reversed { 6 - position } else { position };
                        let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
                        labels.push(b"__name__", b"m", &account, MemoryKind::Workspace);
                        let fields: &[(&[u8], &[u8])] = match index {
                            0 | 2 => &[(b"a", b"b\xffc\xffd")],
                            1 | 6 => &[(b"a", b"b"), (b"c", b"d")],
                            3 => &[(b"c", b"d"), (b"a", b"b")],
                            4 => &[(b"a", b"")],
                            _ => &[],
                        };
                        for &(name, value) in fields {
                            labels.push(name, value, &account, MemoryKind::Workspace);
                        }
                        for (name, value) in [
                            (b"empty".as_slice(), b"".as_slice()),
                            (b"__type__", b"counter"),
                            (b"__unit__", b"bytes"),
                        ] {
                            labels.push(name, value, &account, MemoryKind::Workspace);
                        }
                        labels.push(
                            b"id",
                            index.to_string().as_bytes(),
                            &account,
                            MemoryKind::Workspace,
                        );
                        let hash = label_hash::full(&labels, &control, &account).unwrap();
                        rows.push(Descriptor {
                            labels,
                            ordinal: 100 + 3 * index,
                            hash,
                            drop_name: false,
                            first_order: position,
                            sources: 0..0,
                            kinds: 1,
                            heads: HeadSummary::default(),
                        });
                    }
                    if retained {
                        rosters
                            .projection_output(NodeId(0), rows, &control, &account)
                            .unwrap();
                    } else {
                        // Preserve the physical encounter order in this transfer control.
                        rosters.nodes[0].output = Some(rows);
                    }
                    assert_eq!(rosters.nodes[0].sources.is_some(), retained);
                    let selected: &[&[u8]] = match case {
                        2 => &[b"missing"],
                        3 => &[b"a", b"c", b"a"],
                        4 => &[b"empty", b"__unit__", b"__name__", b"__type__"],
                        5 => &[b"id", b"empty", b"__type__", b"__unit__"],
                        _ => &[],
                    };
                    let names: Vec<_> = selected
                        .iter()
                        .map(|name| {
                            let mut value = AccountedVec::new(&account, MemoryKind::Workspace);
                            value.extend_from_slice(name);
                            value
                        })
                        .collect();
                    let grouping = (case != 0 && case != 6).then_some(names.as_slice());
                    let without = case >= 5;
                    struct Expected {
                        hash: u64,
                        labels: Vec<(Vec<u8>, Vec<u8>)>,
                        members: Vec<usize>,
                    }
                    let mut expected = Vec::<Expected>::new();
                    for descriptor in rosters.descriptors(NodeId(0)) {
                        let labels: Vec<_> = descriptor
                            .labels
                            .0
                            .iter()
                            .filter(|label| {
                                let found = selected.contains(&label.name.as_ref());
                                if without {
                                    &*label.name != b"__name__" && !found
                                } else {
                                    found
                                }
                            })
                            .map(|label| (label.name.to_vec(), label.value.to_vec()))
                            .collect();
                        let hash = if !without && selected.is_empty() {
                            0
                        } else {
                            let mut encoded = Vec::new();
                            for (name, value) in &labels {
                                encoded.extend_from_slice(name);
                                encoded.push(255);
                                encoded.extend_from_slice(value);
                                encoded.push(255);
                            }
                            label_hash::bytes(&encoded, &control, &account).unwrap()
                        };
                        if let Some(group) = expected.iter_mut().find(|group| group.hash == hash) {
                            group.members.push(descriptor.ordinal);
                        } else {
                            expected.push(Expected {
                                hash,
                                labels,
                                members: vec![descriptor.ordinal],
                            });
                        }
                    }
                    if case == 2 {
                        assert_eq!(expected[0].hash, 0xef46_db37_51d8_e999);
                    }
                    if case == 3 {
                        assert_eq!(expected.len(), 4);
                        assert!(expected.iter().any(|group| group.members.len() == 4));
                    }
                    rosters
                        .prepare_groups(
                            NodeId(1),
                            NodeId(0),
                            grouping,
                            without,
                            Some(NodeId(0)),
                            &account,
                            &control,
                        )
                        .unwrap();
                    let actual = rosters.groups(NodeId(1)).unwrap();
                    assert_eq!(actual.len(), expected.len());
                    for (actual, expected) in actual.iter().zip(&expected) {
                        assert_eq!(actual.hash, expected.hash);
                        let labels: Vec<_> = actual
                            .labels
                            .0
                            .iter()
                            .map(|label| (label.name.to_vec(), label.value.to_vec()))
                            .collect();
                        assert_eq!(labels, expected.labels);
                    }
                    assert_eq!(rosters.nodes[0].output.is_some(), retained);
                    assert_eq!(rosters.group_selector(NodeId(1)), Some(NodeId(0)));
                    if expected.len() > 1 {
                        let plan = rosters.group_replay(NodeId(1)).unwrap();
                        let key = group_preparation_replay_key();
                        plan.complete(key, &control, &account).unwrap();
                        for (position, expected) in expected.iter_mut().enumerate() {
                            expected.members.sort_unstable();
                            expected.members.dedup();
                            assert!(
                                plan.activate(
                                    crate::evaluator::RowFilter::One(position),
                                    key,
                                    &control,
                                    &account,
                                )
                                .unwrap()
                            );
                            let mut actual = Vec::new();
                            plan.visit_members(&control, &account, |ordinal| {
                                actual.push(ordinal);
                                Ok(())
                            })
                            .unwrap();
                            assert_eq!(actual, expected.members);
                            if expected.members.len() > 1 {
                                plural_hits += 1;
                            }
                        }
                    } else {
                        assert!(rosters.group_replay(NodeId(1)).is_none());
                    }
                    drop((rosters, names));
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                    complete += 1;
                }
            }
        }
        assert_eq!(complete, 32);
        assert!(plural_hits >= 4);
        eprintln!("group-preparation raw-controls={complete} plural-hit-groups={plural_hits}");
    }

    #[test]
    fn group_preparation_interruptions_release_hash_copy_and_terminal_state() {
        let mut terminal_work = 0;
        for boundary in 0..5 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut rosters =
                group_preparation_input(8, 65_536, 32, false, true, &account, &control);
            let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
            name.extend_from_slice(b"job");
            let start = account.snapshot().work;
            group_hash(
                &rosters.descriptors(NodeId(0))[0].labels,
                Some(std::slice::from_ref(&name)),
                false,
                &control,
                &account,
            )
            .unwrap();
            let hash_work = account.snapshot().work - start;
            let before = account.snapshot();
            let mut operation = || {
                rosters.prepare_groups(
                    NodeId(1),
                    NodeId(0),
                    Some(std::slice::from_ref(&name)),
                    false,
                    Some(NodeId(0)),
                    &account,
                    &control,
                )
            };
            let result = if boundary == 0 {
                operation()
            } else {
                let budget = match boundary {
                    1 => 1,
                    2 => 8192,
                    3 => 1 + hash_work + 8192,
                    _ => terminal_work,
                };
                crate::test_storage::interrupt_after_work(&account, &control, budget, operation)
            };
            let after = account.snapshot();
            if boundary == 0 {
                result.unwrap();
                terminal_work = after.work - before.work;
                assert!(terminal_work > hash_work + 8193);
                assert_eq!(rosters.groups(NodeId(1)).unwrap().len(), 1);
            } else {
                assert_eq!(result, Err(Interrupted::Cancelled));
                assert!(rosters.groups(NodeId(1)).is_none());
                assert!(rosters.group_selector(NodeId(1)).is_none());
                assert_eq!(
                    after.memory[MemoryKind::Workspace as usize].current,
                    before.memory[MemoryKind::Workspace as usize].current
                );
                if boundary == 3 {
                    assert!(
                        after.memory[MemoryKind::Workspace as usize].acquired
                            > before.memory[MemoryKind::Workspace as usize].acquired
                    );
                }
                if boundary == 4 {
                    assert_eq!(after.work - before.work, terminal_work);
                }
            }
            assert_eq!(rosters.descriptors(NodeId(0)).len(), 8);
            assert!(
                rosters
                    .descriptors(NodeId(0))
                    .iter()
                    .all(|row| row.labels.0.len() == 35 && row.labels.0[2].value.len() == 65_543)
            );
            drop((rosters, name));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
            eprintln!("group-preparation interruption={boundary} terminal-work={terminal_work}");
        }
        for retained in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut rosters =
                group_preparation_input(0, 16, 0, false, retained, &account, &control);
            control.cancellation.cancel();
            assert_eq!(
                rosters.prepare_groups(
                    NodeId(1),
                    NodeId(0),
                    None,
                    false,
                    Some(NodeId(0)),
                    &account,
                    &control,
                ),
                Err(Interrupted::Cancelled)
            );
            assert!(rosters.groups(NodeId(1)).is_none());
            drop(rosters);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn shared_proof_owner_keeps_singleton_results_without_a_filter_box() {
        let mut complete = 0;
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for (expression, job) in [
                    ("abs(sum(counter_total))", false),
                    ("abs(sum by(job)(counter_total))", true),
                    ("topk(1,sum(counter_total))", false),
                    ("quantile(.5,sum(counter_total))", false),
                    ("sum(abs(sum by(instance)(counter_total)))", false),
                    ("sum(sum(counter_total))", false),
                ] {
                    for request in [
                        crate::execution::QueryRequest::Instant { time_ms: 2000 },
                        crate::execution::QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                        crate::execution::QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                    ] {
                        let engine = crate::execution::Engine::default();
                        let control = Control::default();
                        let provider = crate::test_storage::FixtureProvider::new(4, page, 2);
                        let options = crate::execution::EngineOptions {
                            delayed_name_removal: delayed,
                            ..crate::execution::EngineOptions::default()
                        };
                        let query = engine
                            .compile(expression.as_bytes(), options, &control)
                            .unwrap();
                        let report = query.collect_reported(&provider, request, &control);
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty() && result.scalar.is_none());
                        assert_eq!(result.series.len(), 1);
                        let row = &result.series[0];
                        assert_eq!(row.labels.0.len(), usize::from(job));
                        if job {
                            assert_eq!(
                                (&*row.labels.0[0].name, &*row.labels.0[0].value),
                                (&b"job"[..], &b"worker"[..])
                            );
                        }
                        let times = match request {
                            crate::execution::QueryRequest::Range { start_ms: 1000, .. } => {
                                &[1000_i64, 2000, 3000][..]
                            }
                            _ => &[2000_i64][..],
                        };
                        assert_eq!(row.points.len(), times.len());
                        assert_eq!(report.observations.output_samples, times.len() as u64);
                        for (point, &time_ms) in row.points.iter().zip(times) {
                            assert_eq!(point.time_ms, time_ms);
                            let crate::result::OwnedValue::Float(value) = &point.value else {
                                panic!("expected complete float output");
                            };
                            assert_eq!(value.to_bits(), (2.0 * (time_ms / 1000) as f64).to_bits());
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        complete += 1;
                    }
                }
            }
        }
        assert_eq!(complete, 108);
        println!("shared-proof-complete results={complete}");
        println!(
            "shared-proof-layout roster_bytes={} legacy_proof_fields_bytes={} shared_proof_bytes={}",
            std::mem::size_of::<NodeRoster>(),
            std::mem::size_of::<Option<NodeId>>()
                + std::mem::size_of::<Option<AccountedBox<crate::aggregate_replay::Plan>>>(),
            std::mem::size_of::<SeriesProof>()
        );
        let mut acquired = Vec::new();
        for demanded in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut rosters = Rosters::new(&account, 2, &control).unwrap();
            let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
            rows.push(Descriptor {
                labels: OwnedLabels::new(&account, MemoryKind::Workspace),
                ordinal: 0,
                hash: 0,
                drop_name: false,
                first_order: 0,
                sources: 0..1,
                kinds: 1,
                heads: HeadSummary::default(),
            });
            rosters.output(NodeId(0), rows, &control, &account).unwrap();
            rosters.certify_schedule(NodeId(0), NodeId(0));
            let before = account.snapshot().memory[MemoryKind::Workspace as usize].acquired;
            rosters
                .prepare_groups(
                    NodeId(1),
                    NodeId(0),
                    None,
                    false,
                    demanded.then_some(NodeId(0)),
                    &account,
                    &control,
                )
                .unwrap();
            assert_eq!(rosters.groups(NodeId(1)).unwrap().len(), 1);
            assert_eq!(rosters.scheduled_selector(NodeId(0)), Some(NodeId(0)));
            assert!(rosters.scheduled_selector(NodeId(1)).is_none());
            assert_eq!(
                rosters.group_selector(NodeId(1)),
                demanded.then_some(NodeId(0))
            );
            assert!(rosters.group_selector(NodeId(0)).is_none());
            assert!(rosters.group_replay(NodeId(1)).is_none());
            let bytes = account.snapshot().memory[MemoryKind::Workspace as usize].acquired - before;
            println!("shared-proof-singleton demanded={demanded} acquired={bytes}");
            acquired.push(bytes);
            drop(rosters);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
        assert_eq!(
            acquired[1], acquired[0],
            "singleton provenance must not allocate an inactive filtering plan"
        );
    }

    #[test]
    fn empty_group_owners_keep_complete_results_and_finish_controls_without_heap_cost() {
        let mut complete = 0;
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for expression in [
                    "topk(1,sum by(id)(m))",
                    "bottomk(1,sum by(id)(m))",
                    "quantile(.5,sum by(id)(m))",
                    "limitk(1,sum by(id)(m))",
                    "limit_ratio(.5,sum by(id)(m))",
                    "histogram_quantile(.5,sum by(le)(m))",
                    "sum(topk(1,sum by(id)(m)))",
                    "abs(sum by(id)(sum by(job,id)(m)))",
                ] {
                    for request in [
                        crate::execution::QueryRequest::Instant { time_ms: 1000 },
                        crate::execution::QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 1000,
                            step_ms: 1000,
                        },
                        crate::execution::QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                    ] {
                        let engine = crate::execution::Engine::default();
                        let control = Control::default();
                        let provider = crate::test_storage::FixtureProvider::new(1, page, 0);
                        let mut options = crate::execution::EngineOptions {
                            delayed_name_removal: delayed,
                            ..crate::execution::EngineOptions::default()
                        };
                        options.parser.experimental_functions = expression.starts_with("limit");
                        let query = engine
                            .compile(expression.as_bytes(), options, &control)
                            .unwrap();
                        let report = query.collect_reported(&provider, request, &control);
                        let result = report.result.as_ref().unwrap();
                        assert!(result.series.is_empty() && result.scalar.is_none());
                        assert!(report.annotations.is_empty());
                        assert_eq!(report.observations.output_samples, 0);
                        assert_eq!(report.observations.samples_fetched, 0);
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        complete += 1;
                    }
                }
            }
        }
        assert_eq!(complete, 144);
        println!("empty-group-complete results={complete}");
        let mut acquired = Vec::new();
        for (demanded, cancelled) in [(false, false), (true, false), (true, true)] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut rosters = Rosters::new(&account, 2, &control).unwrap();
            rosters
                .output(
                    NodeId(0),
                    AccountedVec::new(&account, MemoryKind::Workspace),
                    &control,
                    &account,
                )
                .unwrap();
            let before = account.snapshot().memory[MemoryKind::Workspace as usize].acquired;
            if cancelled {
                control.cancellation.cancel();
            }
            let result = rosters.prepare_groups(
                NodeId(1),
                NodeId(0),
                None,
                false,
                demanded.then_some(NodeId(0)),
                &account,
                &control,
            );
            if cancelled {
                assert_eq!(result, Err(Interrupted::Cancelled));
                assert!(rosters.groups(NodeId(1)).is_none());
            } else {
                result.unwrap();
                assert!(rosters.groups(NodeId(1)).unwrap().is_empty());
            }
            let bytes = account.snapshot().memory[MemoryKind::Workspace as usize].acquired - before;
            println!(
                "empty-group-owner demanded={demanded} cancelled={cancelled} acquired={bytes}"
            );
            acquired.push(bytes);
            drop(rosters);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
        assert_eq!(
            acquired[1], acquired[0],
            "an empty group must preserve control without allocating an unused replay owner"
        );
    }

    #[test]
    fn empty_grouping_observes_outer_metadata_work_and_cancellation() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
        for index in 0..10_000 {
            labels.push(
                format!("label_{index:05}").as_bytes(),
                b"value",
                &account,
                MemoryKind::Workspace,
            );
        }
        // Empty grouping still traverses and releases the complete owned label set.
        let result = crate::test_storage::interrupt_during(&account, &control, || {
            group_key(&mut labels, None, false, &control, &account)?;
            control.check()
        });
        assert_eq!(result, Err(Interrupted::Cancelled));
        drop(labels);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn grouping_keeps_raw_empty_keys_and_first_hash_match() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        for (without, expected) in [
            (false, &[b"a".as_slice(), b"b".as_slice()][..]),
            (true, &[b"c".as_slice()][..]),
        ] {
            let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
            for (name, value) in [
                (b"__name__".as_slice(), b"m".as_slice()),
                (b"a", b""),
                (b"b", b"1"),
                (b"c", b"2"),
            ] {
                labels.push(name, value, &account, MemoryKind::Workspace);
            }
            let names = [b"a", b"b"].map(|name| {
                let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
                owned.extend_from_slice(name);
                owned
            });
            let copied =
                copy_group_key(&labels, Some(&names), without, &control, &account).unwrap();
            group_key(&mut labels, Some(&names), without, &control, &account).unwrap();
            assert_eq!(copied.compare(&labels), std::cmp::Ordering::Equal);
            assert_eq!(
                label_hash::grouping(&copied, &control, &account).unwrap(),
                label_hash::grouping(&labels, &control, &account).unwrap()
            );
            assert_eq!(
                labels
                    .0
                    .iter()
                    .map(|label| &*label.name)
                    .collect::<Vec<_>>(),
                expected
            );
            if !without {
                assert!(labels.0[0].value.is_empty());
                let raw = label_hash::grouping(&labels, &control, &account).unwrap();
                labels.reset_checked(&account, &control).unwrap();
                assert_eq!(labels.0.len(), 1);
                assert_ne!(
                    label_hash::grouping(&labels, &control, &account).unwrap(),
                    raw
                );
            }
        }
        assert_eq!(
            group_position(&[7, 7, 9], 7, |hash| *hash, &control, &account).unwrap(),
            Some(0)
        );
        assert_eq!(
            group_position(&[7, 7, 9], 8, |hash| *hash, &control, &account).unwrap(),
            None
        );
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn copied_group_keys_keep_named_metadata_empty_values_and_source_order() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b""),
            (b"b", b"value"),
        ] {
            source.push(name, value, &account, MemoryKind::Workspace);
        }
        let names = [b"a".as_slice(), b"__name__", b"__type__", b"__unit__"].map(|name| {
            let mut result = AccountedVec::new(&account, MemoryKind::Workspace);
            result.extend_from_slice(name);
            result
        });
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
            let copied = copy_group_key(&source, grouping, without, &control, &account).unwrap();
            assert_eq!(
                copied
                    .0
                    .iter()
                    .map(|label| &*label.name)
                    .collect::<Vec<_>>(),
                expected
            );
            if let Some(label) = copied.0.iter().find(|label| &*label.name == b"a") {
                assert!(label.value.is_empty());
            }
            let mut transferred = source
                .copy_checked(&account, MemoryKind::Workspace, &control)
                .unwrap();
            group_key(&mut transferred, grouping, without, &control, &account).unwrap();
            assert_eq!(copied.compare(&transferred), std::cmp::Ordering::Equal);
        }
        assert_eq!(source.0.len(), 5);
        drop((source, names));
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_matches_copied_keys_without_allocating() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
        for (name, value) in [
            (b"__name__".as_slice(), b"m".as_slice()),
            (b"__type__", b"counter"),
            (b"__unit__", b"bytes"),
            (b"a", b""),
            (b"b", b"kept"),
        ] {
            source.push(name, value, &account, MemoryKind::Workspace);
        }
        source.push(b"z", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
        let groupings: [Option<&[&[u8]]>; 6] = [
            None,
            Some(&[]),
            Some(&[b"missing"]),
            Some(&[b"a", b"a"]),
            Some(&[b"b", b"__name__", b"a", b"__type__", b"__unit__"]),
            Some(&[b"z", b"a", b"z"]),
        ];
        for names in groupings {
            let names: Option<Vec<_>> = names.map(|names| {
                names
                    .iter()
                    .map(|name| {
                        let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
                        owned.extend_from_slice(name);
                        owned
                    })
                    .collect()
            });
            for without in [false, true] {
                let expected = {
                    let copied =
                        copy_group_key(&source, names.as_deref(), without, &control, &account)
                            .unwrap();
                    if !without && names.as_ref().is_none_or(|names| names.is_empty()) {
                        0
                    } else {
                        label_hash::grouping(&copied, &control, &account).unwrap()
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
                    group_hash(&source, names.as_deref(), without, &control, &account).unwrap(),
                    expected
                );
                let owned_work = account.snapshot().work - before.work;
                let after_owned = account.snapshot().work;
                assert_eq!(
                    group_hash_refs(&refs, names.as_deref(), without, &control, &account).unwrap(),
                    expected
                );
                assert_eq!(account.snapshot().work - after_owned, owned_work);
                assert_eq!(account.snapshot().memory, before.memory);
                assert_eq!(source.0.len(), 6);
                assert!(source.0[3].value.is_empty());
                assert_eq!(source.0[5].value.len(), 65_536);
            }
        }
        drop(source);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_preserves_zero_empty_and_delimiter_identity() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let names = [b"a".as_slice(), b"c", b"missing"].map(|name| {
            let mut owned = AccountedVec::new(&account, MemoryKind::Workspace);
            owned.extend_from_slice(name);
            owned
        });
        let mut first = OwnedLabels::new(&account, MemoryKind::Workspace);
        first.push(b"a", b"b\xffc\xffd", &account, MemoryKind::Workspace);
        let mut second = OwnedLabels::new(&account, MemoryKind::Workspace);
        second.push(b"a", b"b", &account, MemoryKind::Workspace);
        second.push(b"c", b"d", &account, MemoryKind::Workspace);
        assert_eq!(
            group_hash(&first, Some(&names[..2]), false, &control, &account).unwrap(),
            group_hash(&second, Some(&names[..2]), false, &control, &account).unwrap()
        );
        for grouping in [None, Some(&[][..])] {
            let before = account.snapshot();
            assert_eq!(
                group_hash(&first, grouping, false, &control, &account),
                Ok(0)
            );
            assert_eq!(account.snapshot().work, before.work);
            let cancelled = Control::default();
            cancelled.cancellation.cancel();
            assert_eq!(
                group_hash(&first, grouping, false, &cancelled, &account),
                Err(Interrupted::Cancelled)
            );
        }
        let empty_digest = 0xef46_db37_51d8_e999;
        assert_eq!(
            group_hash(&first, Some(&names[2..]), false, &control, &account),
            Ok(empty_digest)
        );
        assert_eq!(
            group_hash(&second, Some(&names[..2]), true, &control, &account),
            Ok(empty_digest)
        );
        drop((first, second, names));
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn borrowed_group_hash_observes_long_scans_and_terminal_interruption() {
        for borrowed in [false, true] {
            for shape in 0..3 {
                let mut terminal_work = 0;
                for boundary in 0..4 {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    match shape {
                        0 => {
                            name.extend_from_slice(b"missing");
                            for position in 0..10_000 {
                                source.push(
                                    format!("tag_{position:05}").as_bytes(),
                                    b"omitted",
                                    &account,
                                    MemoryKind::Workspace,
                                );
                            }
                        }
                        1 => {
                            name.extend_from_slice(b"a");
                            source.push(b"a", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
                        }
                        _ => {
                            name.extend_from_slice(&vec![b'a'; 16_384]);
                            source.push(&name, b"value", &account, MemoryKind::Workspace);
                        }
                    }
                    let refs: Vec<_> = source
                        .0
                        .iter()
                        .map(|label| LabelRef {
                            name: &label.name,
                            value: &label.value,
                        })
                        .collect();
                    let before = account.snapshot();
                    let operation = || {
                        if borrowed {
                            group_hash_refs(
                                &refs,
                                Some(std::slice::from_ref(&name)),
                                false,
                                &control,
                                &account,
                            )
                        } else {
                            group_hash(
                                &source,
                                Some(std::slice::from_ref(&name)),
                                false,
                                &control,
                                &account,
                            )
                        }
                    };
                    let result = match boundary {
                        0 => operation(),
                        3 => {
                            control.cancellation.cancel();
                            operation()
                        }
                        _ => crate::test_storage::interrupt_after_work(
                            &account,
                            &control,
                            if boundary == 1 { 64 } else { terminal_work },
                            operation,
                        ),
                    };
                    let work = account.snapshot().work - before.work;
                    if boundary == 0 {
                        assert!(result.is_ok());
                        terminal_work = work;
                        assert!(terminal_work > 64);
                    } else {
                        assert_eq!(result, Err(Interrupted::Cancelled), "{shape}/{boundary}");
                        if boundary == 2 {
                            assert_eq!(work, terminal_work);
                        } else if boundary == 3 {
                            assert_eq!(work, 0);
                        }
                    }
                    assert_eq!(account.snapshot().memory, before.memory);
                    drop((source, name));
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn copied_group_key_cancellation_releases_omitted_and_partial_byte_walks() {
        for case in 0..3 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
            let mut names = AccountedVec::new(&account, MemoryKind::Workspace);
            match case {
                0 => {
                    for index in 0..10_000 {
                        source.push(
                            format!("tag_{index:05}").as_bytes(),
                            b"omitted",
                            &account,
                            MemoryKind::Workspace,
                        );
                    }
                }
                1 => {
                    source.push(b"a", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    name.extend_from_slice(b"a");
                    names.push(name);
                }
                _ => {
                    let value = vec![b'a'; 16_384];
                    source.push(&value, b"value", &account, MemoryKind::Workspace);
                    let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                    name.extend_from_slice(&value);
                    names.push(name);
                }
            }
            let before = account.snapshot().memory[MemoryKind::Workspace as usize].current;
            let budget = if case == 0 { 64 } else { 8192 };
            let result =
                crate::test_storage::interrupt_after_work(&account, &control, budget, || {
                    copy_group_key(&source, Some(&names), false, &control, &account)
                });
            assert!(matches!(result, Err(Interrupted::Cancelled)), "case {case}");
            assert_eq!(
                account.snapshot().memory[MemoryKind::Workspace as usize].current,
                before
            );
            drop((source, names));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn copied_group_key_polls_after_its_final_accounted_charge() {
        let mut terminal_work = 0;
        for boundary in 0..3 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut source = OwnedLabels::new(&account, MemoryKind::Workspace);
            source.push(b"a", b"kept", &account, MemoryKind::Workspace);
            source.push(b"b", &vec![b'x'; 65_536], &account, MemoryKind::Workspace);
            let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
            name.extend_from_slice(b"a");
            let before = account.snapshot();
            let operation = || {
                copy_group_key(
                    &source,
                    Some(std::slice::from_ref(&name)),
                    false,
                    &control,
                    &account,
                )
            };
            let result = if boundary == 0 {
                operation()
            } else {
                let budget = if boundary == 1 { 1 } else { terminal_work };
                crate::test_storage::interrupt_after_work(&account, &control, budget, operation)
            };
            if boundary == 0 {
                let labels = result.unwrap();
                assert_eq!(labels.0.len(), 1);
                assert_eq!(&*labels.0[0].name, b"a");
                assert_eq!(&*labels.0[0].value, b"kept");
                terminal_work = account.snapshot().work - before.work;
                assert!(terminal_work > 1 && terminal_work < 65_536);
                drop(labels);
            } else {
                assert!(
                    matches!(result, Err(Interrupted::Cancelled)),
                    "boundary {boundary}"
                );
                if boundary == 2 {
                    assert_eq!(account.snapshot().work - before.work, terminal_work);
                }
            }
            assert_eq!(
                account.snapshot().memory[MemoryKind::Workspace as usize].current,
                before.memory[MemoryKind::Workspace as usize].current
            );
            println!("{{\"group_copy_boundary\":{boundary},\"terminal_work\":{terminal_work}}}");
            drop((source, name));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn long_grouping_names_and_group_lookup_are_observed_and_cancellable() {
        for names in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let result = if names {
                let name = vec![b'a'; 16_384];
                let mut labels = OwnedLabels::new(&account, MemoryKind::Workspace);
                labels.push(&name, b"value", &account, MemoryKind::Workspace);
                let mut grouping = AccountedVec::new(&account, MemoryKind::Workspace);
                grouping.extend_from_slice(&name);
                crate::test_storage::interrupt_during(&account, &control, || {
                    group_key(&mut labels, Some(&[grouping]), false, &control, &account)
                })
            } else {
                let groups = vec![7u64; 10_000];
                crate::test_storage::interrupt_during(&account, &control, || {
                    group_position(&groups, 8, |hash| *hash, &control, &account).map(|_| ())
                })
            };
            assert_eq!(result, Err(Interrupted::Cancelled));
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn compact_heads_match_source_destructive_heads_for_every_four_step_multiplicity() {
        // Pinned engine.go nextValues keeps an unmatched old head rather than skipping it.
        for mut encoding in 0..9usize.pow(4) {
            let mut counts = [PointCounts::default(); 4];
            let mut floats = VecDeque::new();
            let mut histograms = VecDeque::new();
            let mut summary = HeadSummary::default();
            for (time, count) in counts.iter_mut().enumerate() {
                *count = PointCounts([(encoding % 3) as u8, ((encoding / 3) % 3) as u8]);
                encoding /= 9;
                for _ in 0..count.0[0] {
                    floats.push_back(time);
                }
                for _ in 0..count.0[1] {
                    histograms.push_back(time);
                }
                summary.note(*count, time as i64);
            }
            for (time, count) in counts.into_iter().enumerate() {
                let expected = if floats.front() == Some(&time) {
                    floats.pop_front();
                    Some(1)
                } else if histograms.front() == Some(&time) {
                    histograms.pop_front();
                    Some(2)
                } else {
                    None
                };
                let actual = if count.0[0] > 0 && summary.accepts(1, time as i64) {
                    Some(1)
                } else if count.0[1] > 0 && summary.accepts(2, time as i64) {
                    Some(2)
                } else {
                    None
                };
                assert_eq!(actual, expected);
            }
        }
    }

    #[test]
    fn cleanup_guard_counts_matrix_rows_and_balances_its_metadata_owner() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut hashes = AccountedVec::new(&account, MemoryKind::Workspace);
        hashes.extend([7, 3, 9, 3]);
        let guard = MergeGuard::new(hashes, &control, &account).unwrap();
        assert!(guard.checks(3, &control, &account).unwrap());
        for hash in [0, 7, 9, u64::MAX] {
            assert!(!guard.checks(hash, &control, &account).unwrap());
        }
        drop(guard);
        account.snapshot().assert_memory_released();
    }
}
