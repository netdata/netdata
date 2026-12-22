// SPDX-License-Identifier: GPL-3.0-or-later
// INFO selection, signatures and joins derive from pinned promql/info.go; see NOTICE.
use crate::{
    base::accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    eval::instant_select,
    frontend::{
        ast::{Expr, MatchType, Matcher, NodeId, ParsedExpression},
        number,
        selector::Selector,
    },
    model::annotations::AnnotationBuilder,
    model::label_hash,
    model::label_sets,
    model::result::{OwnedLabels, append_bytes_checked},
    model::value::SampleValueRef,
    plan::catalog::Catalog,
    plan::descriptors::Descriptor,
    plan::preparation::{Prepared, SelectorReference},
    plan::rules::{EvaluationError, EvaluationOptions},
    storage::{
        Control, Interrupted, QueryProvider, SelectionHints, SelectionRequest, Series,
        StorageError, TimeBounds,
    },
    support::{heap_sort, position_index::PositionIndex},
};
use std::fmt::Write;

pub(crate) mod range;

const NAME: &[u8] = b"__name__";
const IDS: [&[u8]; 2] = [b"instance", b"job"];

struct InfoRow {
    labels: OwnedLabels,
    hash: u64,
    signature: usize,
}
/// Distinct label hashes, numbered in the order of their first use. Go keys its maps by them.
struct Hashes {
    values: AccountedVec<u64>,
    index: PositionIndex,
}
impl Hashes {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            values: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
        }
    }

    fn find(
        &self,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, Interrupted> {
        let matches = |position: usize| Ok(self.values[position] == hash);
        self.index.find(hash, matches, control, account)
    }

    /// The number of the hash: the count of the hashes before, if it is new.
    fn add(
        &mut self,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, Interrupted> {
        if let Some(position) = self.find(hash, control, account)? {
            return Ok(position);
        }
        let position = self.values.len();
        self.values.push(hash);
        let values = &self.values;
        self.index
            .insert_new(hash, position, |prior| Ok(values[prior]), control, account)?;
        Ok(position)
    }
}

/// Distinct byte strings, numbered in the order of their first use.
struct Texts {
    values: AccountedVec<AccountedVec<u8>>,
    index: PositionIndex,
}
impl Texts {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            values: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
        }
    }

    fn find(
        &self,
        text: &[u8],
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, Interrupted> {
        let matches =
            |position: usize| label_sets::equal(&self.values[position], text, control, account);
        self.index.find(hash, matches, control, account)
    }

    fn add(
        &mut self,
        text: &[u8],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, Interrupted> {
        let hash = label_hash::bytes(text, control, account)?;
        if let Some(position) = self.find(text, hash, control, account)? {
            return Ok(position);
        }
        let position = self.values.len();
        let mut copy = AccountedVec::new(account, MemoryKind::Workspace);
        append_bytes_checked(&mut copy, text, account, control)?;
        self.values.push(copy);
        let values = &self.values;
        let hash_of = |prior: usize| label_hash::bytes(&values[prior], control, account);
        self.index
            .insert_new(hash, position, hash_of, control, account)?;
        Ok(position)
    }
}

struct Binding {
    labels: OwnedLabels,
    drop_name: bool,
    source: usize,
}
pub(crate) struct Cache {
    /// By the number of the hash of their labels.
    bindings: AccountedVec<Binding>,
    hashes: Hashes,
}
impl Cache {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            bindings: AccountedVec::new(account, MemoryKind::Workspace),
            hashes: Hashes::new(account),
        }
    }

    pub(crate) fn intern(
        &mut self,
        labels: OwnedLabels,
        hash: u64,
        source: usize,
        drop_name: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, Interrupted> {
        let ordinal = self.hashes.add(hash, control, account)?;
        if ordinal == self.bindings.len() {
            self.bindings.push(Binding {
                labels,
                drop_name,
                source,
            });
        }
        Ok(ordinal)
    }

    pub(crate) fn len(&self) -> usize {
        self.bindings.len()
    }

    pub(crate) fn labels(&self, ordinal: usize) -> &OwnedLabels {
        &self.bindings[ordinal].labels
    }

    pub(crate) fn source(&self, ordinal: usize) -> (usize, bool) {
        let binding = &self.bindings[ordinal];
        (binding.source, binding.drop_name)
    }
}
pub(crate) struct Plan {
    rows: AccountedVec<Descriptor>,
    base_hashes: Hashes,
    /// The number of the hash of each base row.
    base_ids: AccountedVec<usize>,
    /// By hash: the base row whose labels Go matches for all rows with the hash.
    base_owners: AccountedVec<usize>,
    ignore: Hashes,
    info: AccountedVec<InfoRow>,
    signatures: Texts,
    names: Texts,
    data_matchers: AccountedVec<Option<Matcher>>,
    reference: SelectorReference,
}
impl Plan {
    fn setup(
        rows: AccountedVec<Descriptor>,
        (node, expression, prepared): (NodeId, &ParsedExpression, &Prepared),
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(Self, AccountedVec<Option<Matcher>>), EvaluationError> {
        let Expr::Call { arguments, .. } = &expression.arena[node].expression else {
            unreachable!("INFO call")
        };
        let reference = prepared.info_reference(expression, arguments[0], control, account)?;
        let mut result = Self {
            rows,
            base_hashes: Hashes::new(account),
            base_ids: AccountedVec::new(account, MemoryKind::Workspace),
            base_owners: AccountedVec::new(account, MemoryKind::Workspace),
            ignore: Hashes::new(account),
            info: AccountedVec::new(account, MemoryKind::Workspace),
            signatures: Texts::new(account),
            names: Texts::new(account),
            data_matchers: AccountedVec::new(account, MemoryKind::Workspace),
            reference,
        };
        let mut name_matchers = AccountedVec::new(account, MemoryKind::Workspace);
        if let Some(selector) = arguments.get(1) {
            let Expr::Selector(selector) = &expression.arena[*selector].expression else {
                unreachable!("INFO label selector")
            };
            for matcher in selector.matchers.iter().flatten() {
                control.check()?;
                account.work(1);
                let copy = Some(matcher.copy_for(Some(account), MemoryKind::Workspace, control)?);
                if label_sets::equal(&matcher.name, NAME, control, account)? {
                    name_matchers.push(copy);
                } else {
                    result.data_matchers.push(copy);
                }
            }
        }
        let mut positive = false;
        for matcher in name_matchers.iter().flatten() {
            control.check()?;
            account.work(1);
            if matches!(matcher.kind, MatchType::Equal | MatchType::Regex) {
                positive = true;
                break;
            }
        }
        if !positive {
            let (kind, value) = if name_matchers.is_empty() {
                (MatchType::Equal, &b"target_info"[..])
            } else {
                (MatchType::Regex, &b".+_info"[..])
            };
            name_matchers.insert(0, Some(matcher(NAME, value, kind, control, account)?));
        }
        Ok((result, name_matchers))
    }

    pub(crate) fn prepare_with<'q, Q: QueryProvider + 'q, E>(
        rows: AccountedVec<Descriptor>,
        call: (NodeId, &ParsedExpression, &Prepared),
        catalog: &Catalog<'q, Q>,
        scope: (
            EvaluationOptions,
            TimeBounds,
            &crate::base::statistics::PrimaryProgress<'_>,
        ),
        control: &Control,
        account: &QueryAccounting,
        mut read: impl FnMut(
            &crate::plan::catalog::SelectedSeries<'q, Q>,
            instant_select::InstantWindow,
        ) -> Result<Option<(i64, bool)>, E>,
    ) -> Result<(Self, AnnotationBuilder), E>
    where
        E: From<EvaluationError> + From<Interrupted> + From<StorageError>,
    {
        let (_, expression, _) = call;
        let (scope, data_bounds, progress) = scope;
        let (mut result, name_matchers) = Self::setup(rows, call, control, account)?;
        let reference = result.reference;
        for position in 0..result.rows.len() {
            // Go's map keeps the last row with a hash.
            result.bind_base(position, &name_matchers, |_| true, control, account)?;
        }
        let mut sites = AccountedVec::new(account, MemoryKind::Workspace);
        let mut notes = AnnotationBuilder::new(account);
        for presence in 1..=3 {
            let Some(mut matchers) = result.identifying_matchers(presence, control, account)?
            else {
                continue;
            };
            result.append_matchers(&name_matchers, &mut matchers, control, account)?;
            let (site, warnings) = catalog.select_info(
                selection_request(reference, scope, &matchers, account),
                control,
                account,
            )?;
            sites.push(site);
            notes.merge(warnings, &expression.source, Some(control), account)?;
        }
        // All selections expand before the source's series-major raw evaluation starts.
        for site in &*sites {
            for ordinal in 0..catalog.info_len(*site) {
                let row = catalog
                    .with_info_series(*site, ordinal, |series| {
                        let views = series.label_views_checked(account, control)?;
                        let labels = OwnedLabels::copy_from_checked(
                            &views,
                            account,
                            MemoryKind::Workspace,
                            control,
                        )?;
                        let mut time_ms = scope.start_ms;
                        let mut productive = false;
                        loop {
                            if let Some((_, histogram)) = read(
                                series,
                                info_window(
                                    EvaluationOptions { time_ms, ..scope },
                                    reference,
                                    data_bounds,
                                ),
                            )? {
                                if histogram {
                                    return Err(E::from(info_type_error(
                                        &labels, control, account,
                                    )?));
                                }
                                progress.add(1);
                                productive = true;
                            }
                            let Some(next) = time_ms
                                .checked_add(scope.step_ms)
                                .filter(|next| *next > time_ms && *next <= scope.end_ms)
                            else {
                                break;
                            };
                            time_ms = next;
                        }
                        let hash = label_hash::full(&labels, control, account)?;
                        Ok(productive.then_some(InfoRow {
                            labels,
                            hash,
                            signature: 0,
                        }))
                    })
                    .expect("INFO series ordinal")?;
                if let Some(row) = row {
                    result.info.push(row);
                }
            }
        }
        let mut hashes = Hashes::new(account);
        let mut ids = AccountedVec::new(account, MemoryKind::Workspace);
        let mut owners = AccountedVec::new(account, MemoryKind::Workspace);
        for (position, row) in result.info.iter().enumerate() {
            let id = hashes.add(row.hash, control, account)?;
            ids.push(id);
            if id == owners.len() {
                owners.push(position);
            } else {
                owners[id] = position;
            }
        }
        for (position, id) in ids.into_iter().enumerate() {
            result.bind_signature(position, owners[id], control, account)?;
        }
        Ok((result, notes))
    }
    /// Bind the next base row to its hash. `replaces`: whether the row takes the place of the owner
    /// that the hash has.
    fn bind_base(
        &mut self,
        position: usize,
        name_matchers: &[Option<Matcher>],
        replaces: impl FnOnce(&Descriptor) -> bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let row = &self.rows[position];
        let name = row.labels.get_checked(NAME, account, control)?;
        let mut ignore = true;
        for matcher in name_matchers.iter().flatten() {
            ignore &= matcher.matches_with(name, Some(account), Some(control))?;
        }
        if ignore {
            self.ignore.add(row.hash, control, account)?;
        }
        let id = self.base_hashes.add(row.hash, control, account)?;
        self.base_ids.push(id);
        if id == self.base_owners.len() {
            self.base_owners.push(position);
        } else if replaces(&self.rows[self.base_owners[id]]) {
            self.base_owners[id] = position;
        }
        Ok(())
    }

    fn identifying_matchers(
        &self,
        presence: u8,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<AccountedVec<Option<Matcher>>>, EvaluationError> {
        let mut values: [Texts; 2] = std::array::from_fn(|_| Texts::new(account));
        let mut found = false;
        for row in &*self.rows {
            control.check()?;
            account.work(1);
            if self.ignore.find(row.hash, control, account)?.is_some() {
                continue;
            }
            let instance = row.labels.get_checked(IDS[0], account, control)?;
            let job = row.labels.get_checked(IDS[1], account, control)?;
            let bits = u8::from(!job.is_empty()) | (u8::from(!instance.is_empty()) << 1);
            if bits != presence {
                continue;
            }
            found = true;
            for (set, value) in values.iter_mut().zip([instance, job]) {
                if !value.is_empty() {
                    set.add(value, control, account)?;
                }
            }
        }
        if !found {
            return Ok(None);
        }
        let mut matchers = AccountedVec::new(account, MemoryKind::Workspace);
        for (name, mut values) in IDS.into_iter().zip(values.map(|set| set.values)) {
            heap_sort::sort_by_with(&mut values, Some(control), Some(account), |a, b| {
                label_sets::compare(a, b, control, account)
            })?;
            let mut pattern = AccountedVec::new(account, MemoryKind::Workspace);
            for (index, value) in values.iter().enumerate() {
                if index != 0 {
                    pattern.push(b'|');
                }
                quote_meta(&mut pattern, value, control, account)?;
            }
            let kind = if values.is_empty() {
                MatchType::Equal
            } else {
                MatchType::Regex
            };
            matchers.push(Some(matcher(name, &pattern, kind, control, account)?));
        }
        Ok(Some(matchers))
    }

    fn bind_signature(
        &mut self,
        position: usize,
        owner: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let row = &self.info[owner];
        let name = row.labels.get_checked(NAME, account, control)?;
        let key = signature(&row.labels, name, control, account)?;
        self.info[position].signature = self.signatures.add(&key, control, account)?;
        let name = self.info[position]
            .labels
            .get_checked(NAME, account, control)?;
        self.names.add(name, control, account)?;
        Ok(())
    }

    fn tie_error(
        &self,
        existing_row: usize,
        new_row: usize,
        timestamp: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<EvaluationError, EvaluationError> {
        let existing = label_sets::render(&self.info[existing_row].labels, control, account)?;
        let new = label_sets::render(&self.info[new_row].labels, control, account)?;
        let mut message = AccountedVec::new(account, MemoryKind::Workspace);
        append_bytes_checked(
            &mut message,
            b"found duplicate series for info metric: existing ",
            account,
            control,
        )?;
        append_bytes_checked(&mut message, &existing, account, control)?;
        write!(message, " @ {}, new ", timestamp).expect("accounted byte writer");
        append_bytes_checked(&mut message, &new, account, control)?;
        write!(message, " @ {timestamp}").expect("accounted byte writer");
        account.work(64);
        Ok(EvaluationError::Runtime(message))
    }

    fn append_matchers(
        &self,
        name_matchers: &[Option<Matcher>],
        matchers: &mut AccountedVec<Option<Matcher>>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        for matcher in self
            .data_matchers
            .iter()
            .chain(name_matchers.iter())
            .flatten()
        {
            matchers.push(Some(matcher.copy_for(
                Some(account),
                MemoryKind::Workspace,
                control,
            )?));
        }
        Ok(())
    }

    pub(crate) fn instant_labels(
        &self,
        timestamps: &[i64],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<Option<(OwnedLabels, u64)>>, EvaluationError> {
        debug_assert_eq!(timestamps.len(), self.info.len());
        let mut step = Step::new(self, account);
        for (position, &time) in timestamps.iter().enumerate() {
            step.consider(position, time, control, account)?;
        }
        let mut output = AccountedVec::new(account, MemoryKind::Workspace);
        for row in 0..self.rows.len() {
            output.push(step.output_labels(row, control, account)?);
        }
        step.check_duplicates()?;
        Ok(output)
    }
}

fn info_type_error(
    labels: &OwnedLabels,
    control: &Control,
    account: &QueryAccounting,
) -> Result<EvaluationError, EvaluationError> {
    let rendered = label_sets::render(labels, control, account)?;
    let mut error = AccountedVec::new(account, MemoryKind::Workspace);
    append_bytes_checked(
        &mut error,
        b"this should be an info metric, with float samples: ",
        account,
        control,
    )?;
    append_bytes_checked(&mut error, &rendered, account, control)?;
    Ok(EvaluationError::Runtime(error))
}

fn matcher(
    name: &[u8],
    value: &[u8],
    kind: MatchType,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Matcher, EvaluationError> {
    let context = AllocationContext::new(account, MemoryKind::Workspace);
    let compiled = if kind == MatchType::Regex {
        Some(
            Selector::compile_checked(value, Some(&context), Some(control))?
                .map_err(EvaluationError::Regex)?,
        )
    } else {
        None
    };
    let mut owned_name = AccountedVec::new(account, MemoryKind::Workspace);
    let mut owned_value = AccountedVec::new(account, MemoryKind::Workspace);
    append_bytes_checked(&mut owned_name, name, account, control)?;
    append_bytes_checked(&mut owned_value, value, account, control)?;
    Ok(Matcher {
        kind,
        name: owned_name,
        value: owned_value,
        compiled,
    })
}

fn quote_meta(
    target: &mut AccountedVec<u8>,
    value: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), Interrupted> {
    for bytes in value.chunks(1024) {
        control.check()?;
        account.work(bytes.len() as u64);
        for byte in bytes {
            if b"\\.+*?()|[]{}^$".contains(byte) {
                target.push(b'\\');
            }
            target.push(*byte);
        }
    }
    Ok(())
}

fn signature(
    labels: &OwnedLabels,
    name: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<AccountedVec<u8>, EvaluationError> {
    let mut selected = OwnedLabels::new(account, MemoryKind::Workspace);
    // ScratchBuilder keeps the explicitly injected name, including an empty name value.
    let mut metric_name = AccountedVec::new(account, MemoryKind::Workspace);
    let mut metric_value = AccountedVec::new(account, MemoryKind::Workspace);
    append_bytes_checked(&mut metric_name, NAME, account, control)?;
    append_bytes_checked(&mut metric_value, name, account, control)?;
    selected.0.push(crate::model::result::OwnedLabel {
        name: metric_name,
        value: metric_value,
    });
    for id in IDS {
        let value = labels.get_checked(id, account, control)?;
        selected.set(id, value, account, MemoryKind::Workspace, control)?;
    }
    let mut result = AccountedVec::new(account, MemoryKind::Workspace);
    label_sets::append(&mut result, &selected, None, control, account)?;
    Ok(result)
}

fn selection_request<'a>(
    reference: SelectorReference,
    scope: EvaluationOptions,
    matchers: &'a [Option<Matcher>],
    account: &'a QueryAccounting,
) -> SelectionRequest<'a> {
    let offset_ms = reference.offset_ns / 1_000_000;
    let bounds = TimeBounds {
        start_ms: reference
            .timestamp_ms
            .unwrap_or(scope.start_ms)
            .wrapping_sub(scope.lookback_ms)
            .wrapping_add(1)
            .wrapping_sub(offset_ms),
        end_ms: reference
            .timestamp_ms
            .unwrap_or(scope.end_ms)
            .wrapping_sub(offset_ms),
    };
    SelectionRequest {
        matchers,
        bounds,
        hints: SelectionHints {
            step_ms: scope.step_ms.max(1),
            function: "info",
            ..SelectionHints::default()
        },
        accounting: Some(account),
    }
}

fn info_window(
    options: EvaluationOptions,
    reference: SelectorReference,
    data_bounds: TimeBounds,
) -> instant_select::InstantWindow {
    let lookup = reference
        .timestamp_ms
        .unwrap_or(options.time_ms)
        .wrapping_sub(reference.offset_ns / 1_000_000);
    instant_select::InstantWindow {
        lookup_ms: lookup,
        lookback_ms: options.lookback_ms,
        delta_ms: options.lookback_ms,
        data_bounds,
    }
}

#[derive(Clone, Copy)]
struct Winner {
    row: usize,
    timestamp: i64,
}
pub(crate) struct Step<'a> {
    plan: &'a Plan,
    /// By signature.
    winners: AccountedVec<Option<Winner>>,
    matches: AccountedVec<usize>,
    seen: Hashes,
    duplicate: bool,
}
impl<'a> Step<'a> {
    pub(crate) fn new(plan: &'a Plan, account: &QueryAccounting) -> Self {
        let mut winners = AccountedVec::new(account, MemoryKind::Workspace);
        winners.resize(plan.signatures.values.len(), None);
        Self {
            plan,
            winners,
            matches: AccountedVec::new(account, MemoryKind::Workspace),
            seen: Hashes::new(account),
            duplicate: false,
        }
    }
    fn output_labels(
        &mut self,
        row: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(OwnedLabels, u64)>, EvaluationError> {
        let Some(labels) = self.enrich(row, control, account)? else {
            return Ok(None);
        };
        let hash = label_hash::full(&labels, control, account)?;
        let prior = self.seen.values.len();
        self.duplicate |= self.seen.add(hash, control, account)? < prior;
        Ok(Some((labels, hash)))
    }

    fn check_duplicates(&self) -> Result<(), EvaluationError> {
        if self.duplicate {
            return Err(EvaluationError::Invalid(
                "vector cannot contain metrics with the same labelset",
            ));
        }
        Ok(())
    }

    fn consider(
        &mut self,
        position: usize,
        timestamp: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        control.check()?;
        account.work(1);
        if let Some((existing, time)) = self.choose(position, timestamp) {
            return Err(self
                .plan
                .tie_error(existing, position, time, control, account)?);
        }
        Ok(())
    }

    fn choose(&mut self, position: usize, timestamp: i64) -> Option<(usize, i64)> {
        let timestamp = number::go_i64(timestamp as f64);
        let winner = &mut self.winners[self.plan.info[position].signature];
        match winner {
            Some(previous) if previous.timestamp == timestamp => {
                return Some((previous.row, timestamp));
            }
            Some(previous) if previous.timestamp > timestamp => {}
            _ => {
                *winner = Some(Winner {
                    row: position,
                    timestamp,
                });
            }
        }
        None
    }

    fn enrich(
        &mut self,
        row: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<OwnedLabels>, EvaluationError> {
        let base = &self.plan.rows[row];
        let plan = self.plan;
        if plan.ignore.find(base.hash, control, account)?.is_some() {
            return Ok(Some(base.labels.copy_checked(
                account,
                MemoryKind::Workspace,
                control,
            )?));
        }
        let owner = &plan.rows[plan.base_owners[plan.base_ids[row]]].labels;
        self.matches.clear();
        for name in &*plan.names.values {
            let signature = signature(owner, name, control, account)?;
            let hash = label_hash::bytes(&signature, control, account)?;
            let id = plan.signatures.find(&signature, hash, control, account)?;
            if let Some(winner) = id.and_then(|id| self.winners[id]) {
                self.matches.push(winner.row);
            }
        }
        heap_sort::sort_by_with(&mut self.matches, Some(control), Some(account), |a, b| {
            self.plan.info[*a]
                .labels
                .compare_checked(&self.plan.info[*b].labels, account, control)
        })?;
        let mut added = OwnedLabels::new(account, MemoryKind::Workspace);
        for matched in &*self.matches {
            for label in &*self.plan.info[*matched].labels.0 {
                control.check()?;
                account.work(1);
                if label_sets::equal(&label.name, NAME, control, account)? {
                    continue;
                }
                if !self.plan.data_matchers.is_empty() {
                    let mut selected = false;
                    for matcher in self.plan.data_matchers.iter().flatten() {
                        selected |=
                            label_sets::equal(&matcher.name, &label.name, control, account)?;
                    }
                    if !selected {
                        continue;
                    }
                }
                let value = added.get_checked(&label.name, account, control)?;
                if !value.is_empty() && !label_sets::equal(value, &label.value, control, account)? {
                    let mut message = AccountedVec::new(account, MemoryKind::Workspace);
                    append_bytes_checked(&mut message, b"conflicting label: ", account, control)?;
                    append_bytes_checked(&mut message, &label.name, account, control)?;
                    return Err(EvaluationError::Runtime(message));
                }
                if base.labels.position(&label.name, account, control)?.is_ok() {
                    continue;
                }
                added.set(
                    &label.name,
                    &label.value,
                    account,
                    MemoryKind::Workspace,
                    control,
                )?;
            }
        }
        if self.matches.is_empty() {
            for matcher in self.plan.data_matchers.iter().flatten() {
                if !matcher.matches_with(b"", Some(account), Some(control))? {
                    return Ok(None);
                }
            }
        }
        let mut labels = base
            .labels
            .copy_checked(account, MemoryKind::Workspace, control)?;
        for label in &*added.0 {
            labels.set(
                &label.name,
                &label.value,
                account,
                MemoryKind::Workspace,
                control,
            )?;
        }
        Ok(Some(labels))
    }
}
