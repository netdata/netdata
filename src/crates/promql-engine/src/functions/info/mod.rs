// SPDX-License-Identifier: GPL-3.0-or-later
// INFO selection, signatures and joins derive from pinned promql/info.go; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    eval::instant_select,
    frontend::{
        ast::{Expr, MatchType, Matcher, NodeId, ParsedExpression},
        number,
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
    storage::{QueryProvider, SelectionHints, SelectionRequest, Series, StorageError, TimeBounds},
    support::{heap_sort, position_index::PositionIndex},
};
use go_regex::Selector;
use std::io::Write;
use std::sync::Arc;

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
    values: Vec<u64>,
    index: PositionIndex,
}
impl Hashes {
    fn new() -> Self {
        Self {
            values: Vec::new(),
            index: PositionIndex::new(),
        }
    }

    fn find(&self, hash: u64, account: &QueryAccounting) -> Option<usize> {
        let matches = |position: usize| self.values[position] == hash;
        self.index.find(hash, matches, account)
    }

    /// The number of the hash: the count of the hashes before, if it is new.
    fn add(&mut self, hash: u64, account: &QueryAccounting) -> usize {
        if let Some(position) = self.find(hash, account) {
            return position;
        }
        let position = self.values.len();
        self.values.push(hash);
        let values = &self.values;
        self.index
            .insert_new(hash, position, |prior| values[prior], account);
        position
    }
}

/// Distinct byte strings, numbered in the order of their first use.
struct Texts {
    values: Vec<Vec<u8>>,
    index: PositionIndex,
}
impl Texts {
    fn new() -> Self {
        Self {
            values: Vec::new(),
            index: PositionIndex::new(),
        }
    }

    fn find(&self, text: &[u8], hash: u64, account: &QueryAccounting) -> Option<usize> {
        let matches = |position: usize| label_sets::equal(&self.values[position], text, account);
        self.index.find(hash, matches, account)
    }

    fn add(&mut self, text: &[u8], account: &QueryAccounting) -> usize {
        let hash = label_hash::bytes(text, account);
        if let Some(position) = self.find(text, hash, account) {
            return position;
        }
        let position = self.values.len();
        let mut copy = Vec::new();
        append_bytes_checked(&mut copy, text, account);
        self.values.push(copy);
        let values = &self.values;
        let hash_of = |prior: usize| label_hash::bytes(&values[prior], account);
        self.index.insert_new(hash, position, hash_of, account);
        position
    }
}

struct Binding {
    labels: OwnedLabels,
    drop_name: bool,
    source: usize,
}
pub(crate) struct Cache {
    /// By the number of the hash of their labels.
    bindings: Vec<Binding>,
    hashes: Hashes,
}
impl Cache {
    pub(crate) fn new() -> Self {
        Self {
            bindings: Vec::new(),
            hashes: Hashes::new(),
        }
    }

    pub(crate) fn intern(
        &mut self,
        labels: OwnedLabels,
        hash: u64,
        source: usize,
        drop_name: bool,
        account: &QueryAccounting,
    ) -> usize {
        let ordinal = self.hashes.add(hash, account);
        if ordinal == self.bindings.len() {
            self.bindings.push(Binding {
                labels,
                drop_name,
                source,
            });
        }
        ordinal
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
    rows: Vec<Descriptor>,
    base_hashes: Hashes,
    /// The number of the hash of each base row.
    base_ids: Vec<usize>,
    /// By hash: the base row whose labels Go matches for all rows with the hash.
    base_owners: Vec<usize>,
    ignore: Hashes,
    info: Vec<InfoRow>,
    signatures: Texts,
    names: Texts,
    data_matchers: Vec<Option<Matcher>>,
    reference: SelectorReference,
}
impl Plan {
    fn setup(
        rows: Vec<Descriptor>,
        (node, expression, prepared): (NodeId, &ParsedExpression, &Prepared),
        account: &QueryAccounting,
    ) -> Result<(Self, Vec<Option<Matcher>>), EvaluationError> {
        let Expr::Call { arguments, .. } = &expression.arena[node].expression else {
            unreachable!("INFO call")
        };
        let reference = prepared.info_reference(expression, arguments[0], account);
        let mut result = Self {
            rows,
            base_hashes: Hashes::new(),
            base_ids: Vec::new(),
            base_owners: Vec::new(),
            ignore: Hashes::new(),
            info: Vec::new(),
            signatures: Texts::new(),
            names: Texts::new(),
            data_matchers: Vec::new(),
            reference,
        };
        let mut name_matchers = Vec::new();
        if let Some(selector) = arguments.get(1) {
            let Expr::Selector(selector) = &expression.arena[*selector].expression else {
                unreachable!("INFO label selector")
            };
            for matcher in selector.matchers.iter().flatten() {
                account.work(1);
                let copy = Some(matcher.copy_for(Some(account)));
                if label_sets::equal(&matcher.name, NAME, account) {
                    name_matchers.push(copy);
                } else {
                    result.data_matchers.push(copy);
                }
            }
        }
        let mut positive = false;
        for matcher in name_matchers.iter().flatten() {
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
            name_matchers.insert(0, Some(matcher(NAME, value, kind, account)?));
        }
        Ok((result, name_matchers))
    }

    pub(crate) fn prepare_with<'q, Q: QueryProvider + 'q, E>(
        rows: Vec<Descriptor>,
        call: (NodeId, &ParsedExpression, &Prepared),
        catalog: &Catalog<'q, Q>,
        scope: (
            EvaluationOptions,
            TimeBounds,
            &crate::base::statistics::PrimaryProgress<'_>,
        ),
        control: &crate::storage::Control,
        account: &QueryAccounting,
        mut read: impl FnMut(
            &crate::plan::catalog::SelectedSeries<'q, Q>,
            instant_select::InstantWindow,
        ) -> Result<Option<(i64, bool)>, E>,
    ) -> Result<(Self, AnnotationBuilder), E>
    where
        E: From<EvaluationError> + From<StorageError>,
    {
        let (_, expression, _) = call;
        let (scope, data_bounds, progress) = scope;
        let (mut result, name_matchers) = Self::setup(rows, call, account)?;
        let reference = result.reference;
        for position in 0..result.rows.len() {
            // Go's map keeps the last row with a hash.
            result.bind_base(position, &name_matchers, |_| true, account);
        }
        let mut sites = Vec::new();
        let mut notes = AnnotationBuilder::new();
        for presence in 1..=3 {
            let Some(mut matchers) = result.identifying_matchers(presence, account)? else {
                continue;
            };
            result.append_matchers(&name_matchers, &mut matchers, account);
            let (site, warnings) = catalog.select_info(
                selection_request(reference, scope, &matchers),
                control,
                account,
            )?;
            sites.push(site);
            notes.merge(warnings, &expression.source, account);
        }
        // All selections expand before the source's series-major raw evaluation starts.
        for series in sites.iter().flat_map(|site| site.rows()) {
            let views = series.label_views_checked(account);
            let labels = OwnedLabels::copy_from_checked(&views, account);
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
                        return Err(E::from(info_type_error(&labels, account)));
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
            let hash = label_hash::full(&labels, account)?;
            if productive {
                result.info.push(InfoRow {
                    labels,
                    hash,
                    signature: 0,
                });
            }
        }
        drop(sites);
        let mut hashes = Hashes::new();
        let mut ids = Vec::new();
        let mut owners = Vec::new();
        for (position, row) in result.info.iter().enumerate() {
            let id = hashes.add(row.hash, account);
            ids.push(id);
            if id == owners.len() {
                owners.push(position);
            } else {
                owners[id] = position;
            }
        }
        for (position, id) in ids.into_iter().enumerate() {
            result.bind_signature(position, owners[id], account)?;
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
        account: &QueryAccounting,
    ) -> () {
        let row = &self.rows[position];
        let name = row.labels.get_checked(NAME, account);
        let mut ignore = true;
        for matcher in name_matchers.iter().flatten() {
            ignore &= matcher.matches_with(name, Some(account));
        }
        if ignore {
            self.ignore.add(row.hash, account);
        }
        let id = self.base_hashes.add(row.hash, account);
        self.base_ids.push(id);
        if id == self.base_owners.len() {
            self.base_owners.push(position);
        } else if replaces(&self.rows[self.base_owners[id]]) {
            self.base_owners[id] = position;
        }
    }

    fn identifying_matchers(
        &self,
        presence: u8,
        account: &QueryAccounting,
    ) -> Result<Option<Vec<Option<Matcher>>>, EvaluationError> {
        let mut values: [Texts; 2] = std::array::from_fn(|_| Texts::new());
        let mut found = false;
        for row in &*self.rows {
            account.work(1);
            if self.ignore.find(row.hash, account).is_some() {
                continue;
            }
            let instance = row.labels.get_checked(IDS[0], account);
            let job = row.labels.get_checked(IDS[1], account);
            let bits = u8::from(!job.is_empty()) | (u8::from(!instance.is_empty()) << 1);
            if bits != presence {
                continue;
            }
            found = true;
            for (set, value) in values.iter_mut().zip([instance, job]) {
                if !value.is_empty() {
                    set.add(value, account);
                }
            }
        }
        if !found {
            return Ok(None);
        }
        let mut matchers = Vec::new();
        for (name, mut values) in IDS.into_iter().zip(values.map(|set| set.values)) {
            heap_sort::sort(&mut values, account, |a, b| {
                label_sets::compare(a, b, account)
            });
            let mut pattern = Vec::new();
            for (index, value) in values.iter().enumerate() {
                if index != 0 {
                    pattern.push(b'|');
                }
                quote_meta(&mut pattern, value, account);
            }
            let kind = if values.is_empty() {
                MatchType::Equal
            } else {
                MatchType::Regex
            };
            matchers.push(Some(matcher(name, &pattern, kind, account)?));
        }
        Ok(Some(matchers))
    }

    fn bind_signature(
        &mut self,
        position: usize,
        owner: usize,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let row = &self.info[owner];
        let name = row.labels.get_checked(NAME, account);
        let key = signature(&row.labels, name, account)?;
        self.info[position].signature = self.signatures.add(&key, account);
        let name = self.info[position].labels.get_checked(NAME, account);
        self.names.add(name, account);
        Ok(())
    }

    fn tie_error(
        &self,
        existing_row: usize,
        new_row: usize,
        timestamp: i64,
        account: &QueryAccounting,
    ) -> EvaluationError {
        let existing = label_sets::render(&self.info[existing_row].labels, account);
        let new = label_sets::render(&self.info[new_row].labels, account);
        let mut message = Vec::new();
        append_bytes_checked(
            &mut message,
            b"found duplicate series for info metric: existing ",
            account,
        );
        append_bytes_checked(&mut message, &existing, account);
        write!(message, " @ {}, new ", timestamp).expect("byte writer");
        append_bytes_checked(&mut message, &new, account);
        write!(message, " @ {timestamp}").expect("byte writer");
        account.work(64);
        EvaluationError::Runtime(message)
    }

    fn append_matchers(
        &self,
        name_matchers: &[Option<Matcher>],
        matchers: &mut Vec<Option<Matcher>>,
        account: &QueryAccounting,
    ) {
        for matcher in self
            .data_matchers
            .iter()
            .chain(name_matchers.iter())
            .flatten()
        {
            matchers.push(Some(matcher.copy_for(Some(account))));
        }
    }

    pub(crate) fn instant_labels(
        &self,
        timestamps: &[i64],
        account: &QueryAccounting,
    ) -> Result<Vec<Option<(OwnedLabels, u64)>>, EvaluationError> {
        debug_assert_eq!(timestamps.len(), self.info.len());
        let mut step = Step::new(self);
        for (position, &time) in timestamps.iter().enumerate() {
            step.consider(position, time, account)?;
        }
        let mut output = Vec::new();
        for row in 0..self.rows.len() {
            output.push(step.output_labels(row, account)?);
        }
        step.check_duplicates()?;
        Ok(output)
    }
}

fn info_type_error(labels: &OwnedLabels, account: &QueryAccounting) -> EvaluationError {
    let rendered = label_sets::render(labels, account);
    let mut error = Vec::new();
    append_bytes_checked(
        &mut error,
        b"this should be an info metric, with float samples: ",
        account,
    );
    append_bytes_checked(&mut error, &rendered, account);
    EvaluationError::Runtime(error)
}

fn matcher(
    name: &[u8],
    value: &[u8],
    kind: MatchType,
    account: &QueryAccounting,
) -> Result<Matcher, EvaluationError> {
    let compiled = if kind == MatchType::Regex {
        Some(Arc::new(
            Selector::compile(value).map_err(EvaluationError::Regex)?,
        ))
    } else {
        None
    };
    let mut owned_name = Vec::new();
    let mut owned_value = Vec::new();
    append_bytes_checked(&mut owned_name, name, account);
    append_bytes_checked(&mut owned_value, value, account);
    Ok(Matcher {
        kind,
        name: owned_name,
        value: owned_value,
        compiled,
    })
}

fn quote_meta(target: &mut Vec<u8>, value: &[u8], account: &QueryAccounting) {
    for bytes in value.chunks(1024) {
        account.work(bytes.len() as u64);
        for byte in bytes {
            if b"\\.+*?()|[]{}^$".contains(byte) {
                target.push(b'\\');
            }
            target.push(*byte);
        }
    }
}

fn signature(
    labels: &OwnedLabels,
    name: &[u8],
    account: &QueryAccounting,
) -> Result<Vec<u8>, EvaluationError> {
    let mut selected = OwnedLabels::new();
    // ScratchBuilder keeps the explicitly injected name, including an empty name value.
    let mut metric_name = Vec::new();
    let mut metric_value = Vec::new();
    append_bytes_checked(&mut metric_name, NAME, account);
    append_bytes_checked(&mut metric_value, name, account);
    selected.0.push(crate::model::result::OwnedLabel {
        name: metric_name,
        value: metric_value,
    });
    for id in IDS {
        let value = labels.get_checked(id, account);
        selected.set(id, value, account);
    }
    let mut result = Vec::new();
    label_sets::append(&mut result, &selected, None, account)?;
    Ok(result)
}

fn selection_request<'a>(
    reference: SelectorReference,
    scope: EvaluationOptions,
    matchers: &'a [Option<Matcher>],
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
    winners: Vec<Option<Winner>>,
    matches: Vec<usize>,
    seen: Hashes,
    duplicate: bool,
}
impl<'a> Step<'a> {
    pub(crate) fn new(plan: &'a Plan) -> Self {
        let winners = vec![None; plan.signatures.values.len()];
        Self {
            plan,
            winners,
            matches: Vec::new(),
            seen: Hashes::new(),
            duplicate: false,
        }
    }
    fn output_labels(
        &mut self,
        row: usize,
        account: &QueryAccounting,
    ) -> Result<Option<(OwnedLabels, u64)>, EvaluationError> {
        let Some(labels) = self.enrich(row, account)? else {
            return Ok(None);
        };
        let hash = label_hash::full(&labels, account)?;
        let prior = self.seen.values.len();
        self.duplicate |= self.seen.add(hash, account) < prior;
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
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        account.work(1);
        if let Some((existing, time)) = self.choose(position, timestamp) {
            return Err(self.plan.tie_error(existing, position, time, account));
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
        account: &QueryAccounting,
    ) -> Result<Option<OwnedLabels>, EvaluationError> {
        let base = &self.plan.rows[row];
        let plan = self.plan;
        if plan.ignore.find(base.hash, account).is_some() {
            return Ok(Some(base.labels.copy_checked(account)));
        }
        let owner = &plan.rows[plan.base_owners[plan.base_ids[row]]].labels;
        self.matches.clear();
        for name in &*plan.names.values {
            let signature = signature(owner, name, account)?;
            let hash = label_hash::bytes(&signature, account);
            let id = plan.signatures.find(&signature, hash, account);
            if let Some(winner) = id.and_then(|id| self.winners[id]) {
                self.matches.push(winner.row);
            }
        }
        heap_sort::sort(&mut self.matches, account, |a, b| {
            self.plan.info[*a]
                .labels
                .compare_checked(&self.plan.info[*b].labels, account)
        });
        let mut added = OwnedLabels::new();
        for matched in &*self.matches {
            for label in &*self.plan.info[*matched].labels.0 {
                account.work(1);
                if label_sets::equal(&label.name, NAME, account) {
                    continue;
                }
                if !self.plan.data_matchers.is_empty() {
                    let mut selected = false;
                    for matcher in self.plan.data_matchers.iter().flatten() {
                        selected |= label_sets::equal(&matcher.name, &label.name, account);
                    }
                    if !selected {
                        continue;
                    }
                }
                let value = added.get_checked(&label.name, account);
                if !value.is_empty() && !label_sets::equal(value, &label.value, account) {
                    let mut message = Vec::new();
                    append_bytes_checked(&mut message, b"conflicting label: ", account);
                    append_bytes_checked(&mut message, &label.name, account);
                    return Err(EvaluationError::Runtime(message));
                }
                if base.labels.position(&label.name, account).is_ok() {
                    continue;
                }
                added.set(&label.name, &label.value, account);
            }
        }
        if self.matches.is_empty() {
            for matcher in self.plan.data_matchers.iter().flatten() {
                if !matcher.matches_with(b"", Some(account)) {
                    return Ok(None);
                }
            }
        }
        let mut labels = base.labels.copy_checked(account);
        for label in &*added.0 {
            labels.set(&label.name, &label.value, account);
        }
        Ok(Some(labels))
    }
}
