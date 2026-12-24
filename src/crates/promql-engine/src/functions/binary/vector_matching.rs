// SPDX-License-Identifier: GPL-3.0-or-later
// Vector matching follows pinned promql/engine.go:3172-3462; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    frontend::{
        ast::{Cardinality, VectorMatching},
        token::TokenKind,
    },
    functions::binary::value::{self, Diagnostic},
    model::label_hash,
    model::label_sets,
    model::result::{OwnedValue, append_bytes_checked},
    plan::rules::{EvaluationError, EvaluationOptions},
    storage::{Control, LabelRef},
    support::position_index::{PositionIndex, SignatureIndex},
};
use std::collections::BTreeMap;

/// The rows of the two operands. A row keeps its position and its labels as long as the query runs.
pub(crate) trait Operands<'a> {
    /// Whether the row can have a sample.
    fn available(&self, side: usize, row: usize) -> bool;

    fn labels(&self, side: usize, row: usize) -> Vec<LabelRef<'a>>;
}

/// The labels that a match reads, as the first row with them has them.
struct Signature {
    side: usize,
    row: usize,
    part: label_sets::MatchingPart,
    hash: u64,
}

/// The row of each side that a result comes from.
type Rows = [u32; 2];

/// In place of a row: a side that gives a fill value, or the side that a set operator does not take.
const NO_ROW: u32 = u32::MAX;

/// The side and the row under which a result is remembered: the row on the "many" side, if there is one.
fn owner(many: usize, rows: Rows) -> (usize, usize) {
    let side = if rows[many] == NO_ROW { 1 - many } else { many };
    (side, rows[side] as usize)
}

/// The result of two rows, once some step had it.
struct CacheEntry {
    rows: Rows,
    /// The series of the output, which has the labels. None before the first point.
    output: Option<u32>,
    key: u64,
    hash: u64,
}

// One entry for each result row.
const _: () = assert!(size_of::<CacheEntry>() <= 32);

pub(crate) struct Cache {
    entries: Vec<CacheEntry>,
    by_key: PositionIndex,
    // The last entry of each row, by its `owner`.
    last: [Vec<u32>; 2],
    // The entries that another one took the place of in `last`, and the entry of each pair that has the key of an
    // earlier one. Most rows have neither.
    others: BTreeMap<Rows, u32>,
}

impl Cache {
    pub(crate) fn new() -> Self {
        Self {
            entries: Vec::new(),
            by_key: PositionIndex::new(),
            last: [Vec::new(), Vec::new()],
            others: BTreeMap::new(),
        }
    }

    /// The entry with the result of these rows.
    fn find(&mut self, many: usize, rows: Rows) -> Option<usize> {
        let (side, row) = owner(many, rows);
        let last = self.last[side].get(row).copied();
        if let Some(entry) = last.and_then(|last| self.entries.get(last as usize))
            && entry.rows == rows
        {
            return last.map(|last| last as usize);
        }
        let position = *self.others.get(&rows)? as usize;
        if self.entries[position].rows == rows {
            self.remember(many, position);
        }
        Some(position)
    }

    /// Makes an entry the last one of its row.
    fn remember(&mut self, many: usize, position: usize) {
        let (side, row) = owner(many, self.entries[position].rows);
        if self.last[side].len() <= row {
            self.last[side].resize(row + 1, u32::MAX);
        }
        let prior = std::mem::replace(&mut self.last[side][row], position as u32);
        if let Some(entry) = self.entries.get(prior as usize) {
            self.others.insert(entry.rows, prior);
        }
    }

    fn insert(&mut self, many: usize, rows: Rows, key: u64, hash: u64) -> usize {
        let position = self.entries.len();
        self.entries.push(CacheEntry {
            rows,
            output: None,
            key,
            hash,
        });
        self.remember(many, position);
        position
    }
}

/// What the labels of the operands say about their match.
pub(crate) struct Plan {
    // The signature of each row of a side, `NO_ROW` for one that is not available.
    sides: [Vec<u32>; 2],
    signatures: Vec<Signature>,
    index: PositionIndex,
}

impl Plan {
    pub(crate) fn new() -> Self {
        Self {
            sides: [Vec::new(), Vec::new()],
            signatures: Vec::new(),
            index: PositionIndex::new(),
        }
    }

    pub(crate) fn rows(&self, side: usize) -> usize {
        self.sides[side].len()
    }

    /// Adds the rows of an operand up to `count`. The rows before them keep their positions.
    pub(crate) fn append_rows<'a>(
        &mut self,
        side: usize,
        count: usize,
        operands: &impl Operands<'a>,
        matching: &VectorMatching,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let start = self.rows(side);
        self.sides[side].reserve(count - start);
        for row in start..count {
            control.check()?;
            let signature = if operands.available(side, row) {
                // Far fewer than 2^32 rows fit into memory.
                self.signature(side, row, operands, matching, account)? as u32
            } else {
                NO_ROW
            };
            self.sides[side].push(signature);
        }
        Ok(())
    }

    fn signature<'a>(
        &mut self,
        side: usize,
        row: usize,
        operands: &impl Operands<'a>,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Result<usize, EvaluationError> {
        let labels = operands.labels(side, row);
        let (part, hash) = label_sets::MatchingPart::new(&labels, matching, account)?;
        let signatures = &mut self.signatures;
        let found = self.index.find(
            hash,
            |position| {
                let first = &signatures[position];
                first.hash == hash
                    && part.of(&labels).same(
                        first.part.of(&operands.labels(first.side, first.row)),
                        matching,
                        account,
                    )
            },
            account,
        );
        if let Some(position) = found {
            return Ok(position);
        }
        let position = signatures.len();
        self.index
            .insert_new(hash, position, |prior| signatures[prior].hash, account);
        signatures.push(Signature {
            side,
            row,
            part,
            hash,
        });
        Ok(position)
    }
}

#[derive(Clone, Copy)]
struct Active {
    row: usize,
    reserved: bool,
}

#[derive(Clone, Copy)]
struct Operand {
    side: usize,
    row: usize,
    position: usize,
    fill: Option<f64>,
}

#[derive(Clone, Copy)]
enum Choice {
    Set(Operand),
    Pair {
        left: Operand,
        right: Operand,
        signature: usize,
    },
}

impl Choice {
    fn rows(self) -> Rows {
        let mut rows = [NO_ROW; 2];
        let operands = match self {
            Self::Set(operand) => [operand; 2],
            Self::Pair { left, right, .. } => [left, right],
        };
        // A fill value stands for a row of the other side, and names that row itself.
        for operand in operands {
            rows[operand.side] = operand.row as u32;
        }
        rows
    }
}

#[derive(Clone, Copy)]
enum Phase {
    StartLeft,
    Left,
    StartRight,
    Right,
    Begin,
    Pairs,
    ReadLeft,
    WaitLeft,
    ReadRight,
    WaitRight,
    Emit,
    Finished,
}

pub(crate) enum Action<'a> {
    Child {
        side: usize,
        position: Option<usize>,
    },
    Sample {
        /// The series of the output, None before its first point.
        output: &'a mut Option<u32>,
        /// The labels of a result without a series.
        labels: Option<Vec<LabelRef<'a>>>,
        hash: u64,
        parts: crate::base::statistics::ValueParts,
    },
    Done(Option<Diagnostic>),
}

pub(crate) struct Step<'a, O> {
    plan: &'a Plan,
    operands: &'a O,
    matching: &'a VectorMatching,
    operator: TokenKind,
    return_bool: bool,
    active: [Vec<Active>; 2],
    active_index: [SignatureIndex; 2],
    duplicate_pairs: [Option<(usize, usize)>; 2],
    reservations: Vec<(usize, u64)>,
    reservation_index: PositionIndex,
    seen: Vec<u64>,
    seen_index: PositionIndex,
    duplicate: bool,
    phase: Phase,
    position: usize,
    retry: bool,
    choice: Option<Choice>,
    values: [Option<crate::base::statistics::ValueParts>; 2],
    last_diagnostic: Option<Diagnostic>,
}

impl<'a, O: Operands<'a>> Step<'a, O> {
    pub(crate) fn new(
        plan: &'a Plan,
        operands: &'a O,
        matching: &'a VectorMatching,
        operator: TokenKind,
        return_bool: bool,
    ) -> Self {
        Self {
            plan,
            operands,
            matching,
            operator,
            return_bool,
            active: [Vec::new(), Vec::new()],
            active_index: [SignatureIndex::new(), SignatureIndex::new()],
            duplicate_pairs: [None, None],
            reservations: Vec::new(),
            reservation_index: PositionIndex::new(),
            seen: Vec::new(),
            seen_index: PositionIndex::new(),
            duplicate: false,
            phase: Phase::StartLeft,
            position: 0,
            retry: false,
            choice: None,
            values: [None, None],
            last_diagnostic: None,
        }
    }

    // The graph supplies dense rows, including placeholders. Active rows
    // retain tick order so a selected operand indexes the unchanged input directly.
    pub(crate) fn activate(
        &mut self,
        side: usize,
        ordinals: impl ExactSizeIterator<Item = usize>,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        debug_assert_eq!(side, usize::from(matches!(self.phase, Phase::Right)));
        self.active[side].reserve(ordinals.len());
        for row in ordinals {
            account.work(1);
            let signature = self.plan.sides[side].get(row);
            if signature.is_none_or(|&signature| signature == NO_ROW) {
                return Err(EvaluationError::Invalid(
                    "binary child replay row is missing",
                ));
            }
            self.active[side].push(Active {
                row,
                reserved: false,
            });
        }
        Ok(())
    }

    pub(crate) fn receive(&mut self, value: crate::base::statistics::ValueParts) {
        let index = match self.phase {
            Phase::WaitLeft => 0,
            Phase::WaitRight => 1,
            _ => unreachable!("binary phase consumes value"),
        };
        self.values[index] = Some(value);
    }

    fn signature(&self, side: usize, active: Active) -> usize {
        self.plan.sides[side][active.row] as usize
    }

    fn operand(&self, index: usize) -> Option<Operand> {
        match self.choice.expect("current binary choice") {
            Choice::Set(value) => (index == 0).then_some(value),
            Choice::Pair { left, right, .. } => Some(if index == 0 { left } else { right }),
        }
    }

    fn swapped(&self) -> bool {
        self.matching.cardinality == Cardinality::OneToMany
    }

    fn record_seen(&mut self, hash: u64, account: &QueryAccounting) {
        if self
            .seen_index
            .find(hash, |position| self.seen[position] == hash, account)
            .is_some()
        {
            self.duplicate = true;
        } else {
            let position = self.seen.len();
            self.seen.push(hash);
            self.seen_index
                .insert_new(hash, position, |prior| self.seen[prior], account);
        }
    }

    /// The labels of the two operands of a result, first those of the "many" side. A set operator takes one of them.
    fn operand_labels(&self, rows: Rows, account: &QueryAccounting) -> [Vec<LabelRef<'a>>; 2] {
        let many = usize::from(self.swapped());
        [many, 1 - many].map(|side| {
            if rows[side] != NO_ROW {
                return self.operands.labels(side, rows[side] as usize);
            }
            if self.operator.is_set() {
                return Vec::new();
            }
            // A fill value has the labels that a row for this match must have.
            let other = self.operands.labels(1 - side, rows[1 - side] as usize);
            label_sets::matched(other, self.matching, account)
        })
    }

    fn result_labels(
        &self,
        [left, right]: [Vec<LabelRef<'a>>; 2],
        options: EvaluationOptions,
        account: &QueryAccounting,
    ) -> Vec<LabelRef<'a>> {
        if self.operator.is_set() {
            return if left.is_empty() { right } else { left };
        }
        label_sets::projected(
            left,
            &right,
            self.operator,
            self.matching,
            !options.delayed_name_removal && self.return_bool,
            account,
        )
    }

    /// The entry with the result of these rows, and the labels if this call made them.
    fn result(
        &self,
        cache: &mut Cache,
        rows: Rows,
        options: EvaluationOptions,
        account: &QueryAccounting,
    ) -> Result<(usize, Option<Vec<LabelRef<'a>>>), EvaluationError> {
        let many = usize::from(self.swapped());
        if let Some(position) = cache.find(many, rows) {
            return Ok((position, None));
        }
        let operands = self.operand_labels(rows, account);
        // Go keeps a result under the bytes of both label sets, with no border between them (`resultMetric`). So these
        // rows can get the labels that other rows made, even if their own would differ. A set operator has no such store.
        let key = label_hash::full_views(operands.iter().flatten().copied(), account)?;
        if self.operator.is_set() {
            let position = cache.insert(many, rows, key, key);
            return Ok((
                position,
                Some(self.result_labels(operands, options, account)),
            ));
        }
        let same = |position: usize| {
            let entry = &cache.entries[position];
            let prior = || self.operand_labels(entry.rows, account);
            entry.key == key && label_sets::same_pair(&prior(), &operands, account)
        };
        if let Some(first) = cache.by_key.find(key, same, account) {
            cache.others.insert(rows, first as u32);
            return Ok((first, None));
        }
        let labels = self.result_labels(operands, options, account);
        let hash = label_hash::full_views(labels.iter().copied(), account)?;
        let position = cache.insert(many, rows, key, hash);
        let key_of = |prior: usize| cache.entries[prior].key;
        cache.by_key.insert_new(key, position, key_of, account);
        Ok((position, Some(labels)))
    }

    fn prepare_active(&mut self, side: usize, account: &QueryAccounting) {
        let active = &self.active[side];
        let signatures = &self.plan.sides[side];
        let index = &mut self.active_index[side];
        for position in 0..active.len() {
            account.work(1);
            let signature = signatures[active[position].row] as usize;
            let key_of = |prior: usize| signatures[active[prior].row] as usize;
            if let Some(prior) = index.find(signature, key_of, account) {
                self.duplicate_pairs[side].get_or_insert((position, prior));
            } else {
                index.insert_new(
                    signature,
                    position,
                    self.plan.signatures.len(),
                    key_of,
                    account,
                );
            }
        }
    }

    fn first_active(
        &self,
        side: usize,
        signature: usize,
        account: &QueryAccounting,
    ) -> Option<usize> {
        self.active_index[side].find(
            signature,
            |position| self.signature(side, self.active[side][position]),
            account,
        )
    }

    fn reservation_position(&self, signature: usize, account: &QueryAccounting) -> (usize, usize) {
        let many = usize::from(self.swapped());
        if let Some(position) = self.first_active(many, signature, account) {
            return (many, position);
        }
        (
            1 - many,
            self.first_active(1 - many, signature, account)
                .expect("chosen signature has an active row"),
        )
    }

    fn reserve_pair(
        &mut self,
        signature: usize,
        hash: u64,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let (reserved_side, reserved_position) = self.reservation_position(signature, account);
        if self.matching.cardinality == Cardinality::OneToOne {
            if self.active[reserved_side][reserved_position].reserved {
                return Err(EvaluationError::Invalid(
                    "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)",
                ));
            }
        } else {
            let key_hash = reservation_hash(signature, hash);
            if self
                .reservation_index
                .find(
                    key_hash,
                    |position| self.reservations[position] == (signature, hash),
                    account,
                )
                .is_some()
            {
                return Err(EvaluationError::Invalid(
                    "multiple matches for labels: grouping labels must ensure unique matches",
                ));
            }
            let position = self.reservations.len();
            self.reservations.push((signature, hash));
            self.reservation_index.insert_new(
                key_hash,
                position,
                |prior| {
                    let (signature, hash) = self.reservations[prior];
                    reservation_hash(signature, hash)
                },
                account,
            );
        }
        self.active[reserved_side][reserved_position].reserved = true;
        Ok(())
    }

    fn reserved(&self, signature: usize, account: &QueryAccounting) -> bool {
        let (side, position) = self.reservation_position(signature, account);
        self.active[side][position].reserved
    }

    fn validate(&self, account: &QueryAccounting) -> Result<(), EvaluationError> {
        if self.operator.is_set() {
            return Ok(());
        }
        let side = usize::from(!self.swapped());
        if let Some((position, previous)) = self.duplicate_pairs[side] {
            let active = &self.active[side][position];
            let previous = &self.active[side][previous];
            account.work(1);
            let row = self.operands.labels(side, active.row);
            let prior = self.operands.labels(side, previous.row);
            let mut a = label_sets::render(&row[..], account);
            let mut b = label_sets::render(&prior[..], account);
            let group = label_sets::matched(row, self.matching, account);
            let group = label_sets::render(&group[..], account);
            if label_sets::compare(&a, &b, account).is_gt() {
                std::mem::swap(&mut a, &mut b);
            }
            let mut message = Vec::new();
            let side_name = if self.swapped() {
                &b"left"[..]
            } else {
                &b"right"[..]
            };
            for bytes in [
                &b"found duplicate series for the match group "[..],
                &group,
                b" on the ",
                side_name,
                b" hand-side of the operation: [",
                &a,
                b", ",
                &b,
                b"];many-to-many matching not allowed: matching labels must be unique on one side",
            ] {
                append_bytes_checked(&mut message, bytes, account);
            }
            return Err(EvaluationError::Runtime(message));
        }
        Ok(())
    }

    fn present(&self, side: usize, signature: usize, account: &QueryAccounting) -> bool {
        self.first_active(side, signature, account).is_some()
    }

    fn choose(&mut self, account: &QueryAccounting) -> bool {
        loop {
            account.work(1);
            if self.operator.is_set() {
                let side = usize::from(self.retry);
                let Some(active) = self.active[side].get(self.position).copied() else {
                    if self.operator == TokenKind::LOR && !self.retry {
                        self.retry = true;
                        self.position = 0;
                        continue;
                    }
                    return false;
                };
                self.position += 1;
                let signature = self.signature(side, active);
                let present = if self.operator == TokenKind::LOR && !self.retry {
                    false
                } else {
                    self.present(1 - side, signature, account)
                };
                let keep = match self.operator {
                    TokenKind::LAND => present,
                    TokenKind::LUNLESS => !present,
                    TokenKind::LOR => !self.retry || !present,
                    _ => unreachable!(),
                };
                if !keep {
                    continue;
                }
                self.choice = Some(Choice::Set(Operand {
                    side,
                    row: active.row,
                    position: self.position - 1,
                    fill: None,
                }));
                return true;
            }
            let many = usize::from(self.swapped());
            let one = 1 - many;
            let side = if self.retry { one } else { many };
            let Some(active) = self.active[side].get(self.position).copied() else {
                if !self.retry && self.matching.fill_left.is_some() {
                    self.retry = true;
                    self.position = 0;
                    continue;
                }
                return false;
            };
            self.position += 1;
            let signature = self.signature(side, active);
            let own = Operand {
                side,
                row: active.row,
                position: self.position - 1,
                fill: None,
            };
            let (left, right) = if self.retry {
                if self.reserved(signature, account) {
                    continue;
                }
                let fake = Operand {
                    fill: self.matching.fill_left,
                    ..own
                };
                (fake, own)
            } else {
                let right = if let Some(position) = self.first_active(one, signature, account) {
                    Operand {
                        side: one,
                        row: self.active[one][position].row,
                        position,
                        fill: None,
                    }
                } else if let Some(fill) = self.matching.fill_right {
                    Operand {
                        fill: Some(fill),
                        ..own
                    }
                } else {
                    continue;
                };
                (own, right)
            };
            self.choice = Some(Choice::Pair {
                left,
                right,
                signature,
            });
            return true;
        }
    }

    pub(crate) fn advance<'b>(
        &mut self,
        options: EvaluationOptions,
        cache: &'b mut Cache,
        account: &QueryAccounting,
    ) -> Result<Action<'b>, EvaluationError>
    where
        'a: 'b,
    {
        loop {
            account.work(1);
            match self.phase {
                Phase::StartLeft => {
                    self.phase = Phase::Left;
                    return Ok(Action::Child {
                        side: 0,
                        position: None,
                    });
                }
                Phase::Left => self.phase = Phase::StartRight,
                Phase::StartRight => {
                    self.phase = Phase::Right;
                    return Ok(Action::Child {
                        side: 1,
                        position: None,
                    });
                }
                Phase::Right => {
                    self.phase = Phase::Begin;
                }
                Phase::Begin => {
                    let empty = self.active[0].is_empty() || self.active[1].is_empty();
                    if !self.operator.is_set()
                        && empty
                        && (self.active[0].is_empty() && self.active[1].is_empty()
                            || self.matching.fill_left.is_none()
                                && self.matching.fill_right.is_none())
                    {
                        self.phase = Phase::Finished;
                        continue;
                    }
                    if self.operator.is_set() {
                        let side = usize::from(self.operator != TokenKind::LOR);
                        if !self.active[1 - side].is_empty() {
                            self.prepare_active(side, account);
                        }
                    } else {
                        let one = usize::from(!self.swapped());
                        self.prepare_active(one, account);
                        self.validate(account)?;
                        self.prepare_active(1 - one, account);
                    }
                    self.phase = Phase::Pairs;
                }
                Phase::Pairs => {
                    let chosen = self.choose(account);
                    self.phase = if chosen {
                        Phase::ReadLeft
                    } else {
                        Phase::Finished
                    };
                }
                Phase::ReadLeft | Phase::ReadRight => {
                    let index = usize::from(matches!(self.phase, Phase::ReadRight));
                    let Some(operand) = self.operand(index) else {
                        self.phase = Phase::Emit;
                        continue;
                    };
                    if let Some(value) = operand.fill {
                        self.values[index] = Some(crate::base::statistics::ValueParts::new(
                            OwnedValue::Float(value),
                            account,
                        ));
                        self.phase = if index == 0 {
                            Phase::ReadRight
                        } else {
                            Phase::Emit
                        };
                    } else {
                        self.phase = if index == 0 {
                            Phase::WaitLeft
                        } else {
                            Phase::WaitRight
                        };
                        return Ok(Action::Child {
                            side: operand.side,
                            position: Some(operand.position),
                        });
                    }
                }
                Phase::WaitLeft | Phase::WaitRight => {
                    let index = usize::from(matches!(self.phase, Phase::WaitRight));
                    if self.values[index].is_none() {
                        return Err(EvaluationError::Invalid("binary operand replay is empty"));
                    }
                    self.phase = if index == 0 {
                        Phase::ReadRight
                    } else {
                        Phase::Emit
                    };
                }
                Phase::Emit => {
                    self.phase = Phase::Pairs;
                    let value = self.values[0].take().expect("first replay value");
                    let choice = self.choice.expect("binary choice");
                    let rows = choice.rows();
                    let (position, made, parts) = match choice {
                        Choice::Set(_) => {
                            let (position, made) = self.result(cache, rows, options, account)?;
                            (position, made, value)
                        }
                        Choice::Pair { signature, .. } => {
                            let other = self.values[1].take().expect("second replay value");
                            let (lhs, rhs) = if self.swapped() {
                                (other, value)
                            } else {
                                (value, other)
                            };
                            let pair =
                                value::evaluate(self.operator, lhs.value, rhs.value, account)?;
                            if pair.diagnostic.is_some() {
                                self.last_diagnostic = pair.diagnostic;
                            }
                            let Some(mut value) = pair.value else {
                                continue;
                            };
                            let (position, made) = self.result(cache, rows, options, account)?;
                            self.reserve_pair(signature, cache.entries[position].hash, account)?;
                            if self.return_bool {
                                value = OwnedValue::Float(f64::from(pair.keep));
                            } else if !pair.keep {
                                continue;
                            }
                            drop((lhs.float_samples, rhs.float_samples));
                            let parts = crate::base::statistics::ValueParts::new(value, account);
                            (position, made, parts)
                        }
                    };
                    let entry = &mut cache.entries[position];
                    // A comparison can drop the first values of a pair, and the labels with them.
                    let labels = entry.output.is_none().then(|| {
                        made.unwrap_or_else(|| {
                            let operands = self.operand_labels(entry.rows, account);
                            self.result_labels(operands, options, account)
                        })
                    });
                    self.record_seen(entry.hash, account);
                    return Ok(Action::Sample {
                        output: &mut entry.output,
                        labels,
                        hash: entry.hash,
                        parts,
                    });
                }
                Phase::Finished => {
                    if self.duplicate
                        && (!options.delayed_name_removal || options.start_ms != options.end_ms)
                    {
                        return Err(EvaluationError::Invalid(
                            "vector cannot contain metrics with the same labelset",
                        ));
                    }
                    return Ok(Action::Done(self.last_diagnostic));
                }
            }
        }
    }
}

fn reservation_hash(signature: usize, hash: u64) -> u64 {
    label_hash::avalanche(signature as u64) ^ hash.rotate_left(17)
}

#[cfg(test)]
mod tests {

    use super::*;
    use crate::{base::accounting::QueryAccounting, model::result::OwnedLabels, storage::LabelRef};

    /// None is a row that is not available.
    type TestRows = [Vec<Option<OwnedLabels>>; 2];

    impl<'a> Operands<'a> for &'a TestRows {
        fn available(&self, side: usize, row: usize) -> bool {
            self[side][row].is_some()
        }

        fn labels(&self, side: usize, row: usize) -> Vec<LabelRef<'a>> {
            self[side][row].as_ref().expect("available row").views()
        }
    }

    fn append(
        plan: &mut Plan,
        rows: &TestRows,
        counts: [usize; 2],
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        for (side, count) in counts.into_iter().enumerate() {
            plan.append_rows(side, count, &rows, matching, &Control::default(), account)?;
        }
        Ok(())
    }

    fn plan(
        rows: &TestRows,
        matching: &VectorMatching,
        account: &QueryAccounting,
    ) -> Result<Plan, EvaluationError> {
        let mut plan = Plan::new();
        let counts = [rows[0].len(), rows[1].len()];
        append(&mut plan, rows, counts, matching, account).map(|()| plan)
    }

    #[test]
    fn matching_signatures_borrow_bytes() {
        for count in [0, 1, 8] {
            for mode in 0..3 {
                for collapsed in [false, true] {
                    for reverse in [false, true] {
                        for width in [16, 4096] {
                            let account = QueryAccounting::default();
                            let mut matching = VectorMatching::default();
                            if mode != 0 {
                                let mut names = Vec::new();
                                let name = Vec::from(if mode == 1 { &b"job"[..] } else { b"id" });
                                names.push(name);
                                matching.labels = Some(names);
                                matching.on = mode == 1;
                            }
                            let sides = std::array::from_fn(|side| {
                                let mut rows = Vec::new();
                                for physical in 0..count {
                                    let position = if (side == 1) != reverse {
                                        count - physical - 1
                                    } else {
                                        physical
                                    };
                                    let identity = format!("{position:06}");
                                    let mut value = vec![b'x'; width];
                                    if !collapsed {
                                        value[0] = b'a' + position as u8;
                                    }
                                    rows.push(Some(OwnedLabels::copy_from(&[
                                        LabelRef {
                                            name: b"__name__",
                                            value: if side == 0 { b"m" } else { b"n" },
                                        },
                                        LabelRef {
                                            name: b"id",
                                            value: identity.as_bytes(),
                                        },
                                        LabelRef {
                                            name: b"job",
                                            value: &value,
                                        },
                                    ])));
                                }
                                rows
                            });
                            let plan = plan(&sides, &matching, &account).unwrap();
                            let unique = mode == 0 || !collapsed;
                            assert_eq!(
                                plan.signatures.len(),
                                if unique {
                                    count
                                } else {
                                    usize::from(count != 0)
                                }
                            );
                            for (side, rows) in plan.sides.iter().enumerate() {
                                let expected = (0..count as u32)
                                    .map(|physical| {
                                        if !unique {
                                            0
                                        } else if side == 0 {
                                            physical
                                        } else {
                                            count as u32 - physical - 1
                                        }
                                    })
                                    .collect::<Vec<_>>();
                                assert_eq!(*rows, expected);
                            }
                        }
                    }
                }
            }
        }
    }

    #[test]
    fn rows_that_come_later_match_as_if_they_were_there_at_the_start() {
        let account = QueryAccounting::default();
        let mut names = Vec::new();
        let name = b"job".to_vec();
        names.push(name);
        let matching = VectorMatching {
            on: true,
            labels: Some(names),
            ..Default::default()
        };
        // Each number is the job of a row; a row without one is not available.
        let jobs = [
            [Some(1), None, Some(2), Some(1), Some(3), Some(4)],
            [Some(2), Some(4), Some(3), None, Some(1), Some(5)],
        ];
        let rows: TestRows = [0, 1].map(|side: usize| {
            let mut rows = Vec::new();
            for (ordinal, job) in jobs[side].into_iter().enumerate() {
                let Some(job) = job else {
                    rows.push(None);
                    continue;
                };
                let label = |name, value| LabelRef { name, value };
                let (id, job) = (ordinal.to_string(), job.to_string());
                let fields = [
                    label(&b"id"[..], id.as_bytes()),
                    label(&b"job"[..], job.as_bytes()),
                ];
                rows.push(Some(OwnedLabels::copy_from(&fields)));
            }
            rows
        });
        for (left, right) in [(0, 0), (0, 6), (6, 0), (1, 4), (3, 3), (5, 1)] {
            let mut plan = Plan::new();
            append(&mut plan, &rows, [left, right], &matching, &account).unwrap();
            // One row at a time on the left, two on the right.
            for step in 0..6 {
                let counts = [(plan.rows(0) + 1).min(6), (plan.rows(1) + 2).min(6)];
                append(&mut plan, &rows, counts, &matching, &account)
                    .unwrap_or_else(|_| panic!("step {step}"));
            }
            assert_eq!(plan.signatures.len(), 5);
            for (side, plan_side) in plan.sides.iter().enumerate() {
                assert_eq!(plan_side.len(), 6);
                for (ordinal, &signature) in plan_side.iter().enumerate() {
                    let Some(job) = jobs[side][ordinal] else {
                        assert_eq!(signature, NO_ROW);
                        continue;
                    };
                    let owner = &plan.signatures[signature as usize];
                    assert_eq!(jobs[owner.side][owner.row], Some(job));
                }
            }
            let mut owners: Vec<_> = plan
                .signatures
                .iter()
                .map(|owner| jobs[owner.side][owner.row])
                .collect();
            owners.sort_unstable();
            assert_eq!(owners, [1, 2, 3, 4, 5].map(Some));
        }
    }

    #[test]
    fn matching_signature_ids_keep_mixed_views_and_reject_late_selected_fields() {
        let account = QueryAccounting::default();
        let mut names = Vec::new();
        for name in [b"a", b"c"] {
            let field = name.to_vec();
            names.push(field);
        }
        let matching = VectorMatching {
            on: true,
            labels: Some(names),
            ..Default::default()
        };
        let rows = |sources: &[&[LabelRef<'_>]]| {
            let rows = sources.iter();
            rows.map(|fields| Some(OwnedLabels::copy_from(fields)))
                .collect::<Vec<_>>()
        };
        let base = [
            LabelRef {
                name: b"a",
                value: b"w",
            },
            LabelRef {
                name: b"c",
                value: b"x",
            },
        ];
        let interleaved = [
            base[0],
            LabelRef {
                name: b"b",
                value: b"ignored",
            },
            base[1],
        ];
        let reversed = [base[1], base[0]];
        let changed = [
            base[0],
            LabelRef {
                name: b"c",
                value: b"y",
            },
        ];
        let left = rows(&[&interleaved, &base, &reversed]);
        let right = rows(&[&base, &changed, &interleaved]);
        let mixed = plan(&[left, right], &matching, &account).unwrap();
        assert_eq!(mixed.signatures.len(), 3);
        assert_eq!(mixed.sides, [[0, 0, 1], [0, 2, 0]]);
        let bytes = vec![b'x'; crate::model::label_encoding::FIELD_BOUNDARY];
        let invalid = [
            base[0],
            LabelRef {
                name: b"c",
                value: &bytes,
            },
        ];
        let rows = [rows(&[&base]), rows(&[&base, &invalid])];
        let result = plan(&rows, &matching, &account);
        assert!(matches!(result, Err(EvaluationError::Runtime(ref message))
            if &**message == crate::model::label_encoding::TOO_LONG.as_bytes()));
    }
}
