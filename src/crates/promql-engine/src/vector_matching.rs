// SPDX-License-Identifier: GPL-3.0-or-later
// Vector matching follows pinned promql/engine.go:3172-3462; see NOTICE.
use crate::{
    accounting::{AccountedBox, AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    binary_labels,
    binary_value::{self, Diagnostic},
    evaluator::{EvaluatedSample, EvaluationError, EvaluationOptions},
    evaluator_roster::Descriptor,
    frontend::{
        ast::{Cardinality, NodeId, VectorMatching},
        token::TokenKind,
    },
    label_hash,
    position_index::{PositionIndex, SignatureIndex},
    result::{OwnedLabels, OwnedValue, append_bytes_checked},
    sample_labels::SampleLabels,
    storage::{Control, Interrupted},
};
pub(crate) struct Side {
    pub(crate) rows: AccountedVec<Descriptor>,
    signatures: AccountedVec<usize>,
    ordinal_positions: Option<AccountedBox<AccountedVec<usize>>>,
}
struct Key<'a> {
    labels: binary_labels::MatchingLabels<'a>,
    hash: u64,
}
enum CacheKey {
    // Original-side positions remain valid for this Plan's immutable labels.
    Rows([usize; 2]),
    Encoded(AccountedBox<AccountedVec<u8>>),
}
struct CacheEntry {
    key: CacheKey,
    hash: u64,
    labels: OwnedLabels,
}
pub(crate) struct Cache {
    entries: AccountedVec<CacheEntry>,
    index: PositionIndex,
}
impl Cache {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            entries: AccountedVec::new(account, MemoryKind::Workspace),
            index: PositionIndex::new(account),
        }
    }
    fn position(
        &self,
        sides: &[Side; 2],
        many: usize,
        operands: [&OwnedLabels; 2],
        rows: Option<[usize; 2]>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(u64, Option<usize>), EvaluationError> {
        let hash = label_hash::full_pair(operands[0], operands[1], control, account)?;
        let position = self.index.find(
            hash,
            |position| {
                let entry = &self.entries[position];
                if entry.hash != hash {
                    return Ok(false);
                }
                match &entry.key {
                    CacheKey::Rows(stored) => {
                        if rows == Some(*stored) {
                            return Ok(true);
                        }
                        binary_labels::same_pair(
                            [
                                &sides[many].rows[stored[many]].labels,
                                &sides[1 - many].rows[stored[1 - many]].labels,
                            ],
                            operands,
                            control,
                            account,
                        )
                    }
                    CacheKey::Encoded(stored) => {
                        binary_labels::equal_encoded(stored, operands, control, account)
                    }
                }
            },
            control,
            account,
        )?;
        Ok((hash, position))
    }
}
pub(crate) struct Plan {
    pub(crate) sides: [Side; 2],
    signature_count: usize,
}
impl Side {
    fn new(
        rows: AccountedVec<Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        let mut ordered = true;
        for pair in rows.windows(2) {
            control.check()?;
            account.work(1);
            ordered &= pair[0].ordinal <= pair[1].ordinal;
        }
        let ordinal_positions = if ordered {
            None
        } else {
            let mut positions = AccountedVec::new(account, MemoryKind::Workspace);
            for position in 0..rows.len() {
                control.check()?;
                account.work(1);
                positions.push(position);
            }
            crate::evaluator_order::sort(&mut positions, control, account, |left, right| {
                (rows[*left].ordinal, *left).cmp(&(rows[*right].ordinal, *right))
            })?;
            Some(AccountedBox::new(
                positions,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ))
        };
        Ok(Self {
            rows,
            signatures: AccountedVec::new(account, MemoryKind::Workspace),
            ordinal_positions,
        })
    }
    fn row_position(&self, position: usize) -> usize {
        self.ordinal_positions
            .as_ref()
            .map_or(position, |rows| rows[position])
    }
}
impl Plan {
    pub(crate) fn new(
        left: AccountedVec<Descriptor>,
        right: AccountedVec<Descriptor>,
        matching: &VectorMatching,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, EvaluationError> {
        let mut sides = [
            Side::new(left, control, account)?,
            Side::new(right, control, account)?,
        ];
        let signature_count = {
            let mut keys = AccountedVec::<Key<'_>>::new(account, MemoryKind::Workspace);
            let mut index = PositionIndex::new(account);
            let [left, right] = &mut sides;
            for (rows, signatures) in [
                (&left.rows, &mut left.signatures),
                (&right.rows, &mut right.signatures),
            ] {
                for row in &**rows {
                    if !row.available() {
                        signatures.push(usize::MAX);
                        continue;
                    }
                    let (labels, hash) = binary_labels::MatchingLabels::new(
                        &row.labels,
                        matching,
                        control,
                        account,
                    )?;
                    let found = index.find(
                        hash,
                        |position| {
                            Ok(keys[position].hash == hash
                                && labels.same(
                                    keys[position].labels,
                                    matching,
                                    control,
                                    account,
                                )?)
                        },
                        control,
                        account,
                    )?;
                    let signature = if let Some(position) = found {
                        position
                    } else {
                        let position = keys.len();
                        keys.push(Key { labels, hash });
                        index.insert_new(
                            hash,
                            position,
                            |prior| Ok(keys[prior].hash),
                            control,
                            account,
                        )?;
                        position
                    };
                    signatures.push(signature);
                }
            }
            control.check()?;
            keys.len()
        };
        Ok(Self {
            sides,
            signature_count,
        })
    }
    fn position(
        &self,
        side: usize,
        sample: &EvaluatedSample<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, EvaluationError> {
        let side = &self.sides[side];
        let (mut left, mut right) = (0, side.rows.len());
        while left < right {
            control.check()?;
            account.work(1);
            let middle = left + (right - left) / 2;
            if side.rows[side.row_position(middle)].ordinal < sample.ordinal {
                left = middle + 1;
            } else {
                right = middle;
            }
        }
        for position in left..side.rows.len() {
            control.check()?;
            account.work(1);
            let position = side.row_position(position);
            let row = &side.rows[position];
            if row.ordinal != sample.ordinal {
                break;
            }
            if binary_labels::same(&row.labels, &sample.labels, control, account)? {
                return Ok(position);
            }
        }
        Err(EvaluationError::Invalid(
            "binary child replay row is missing",
        ))
    }
}

#[derive(Clone, Copy)]
struct Active {
    row: usize,
    kind: u8,
    reserved: bool,
}
#[derive(Clone, Copy)]
struct Operand {
    side: usize,
    row: usize,
    kind: u8,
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
        ordinal: Option<&'a usize>,
    },
    Sample(EvaluatedSample<'a>),
    Done(Option<Diagnostic>),
}
pub(crate) struct Step<'a> {
    plan: &'a Plan,
    matching: &'a VectorMatching,
    operator: TokenKind,
    return_bool: bool,
    active: [AccountedVec<Active>; 2],
    active_index: [SignatureIndex; 2],
    duplicate_pairs: [Option<(usize, usize)>; 2],
    reservations: AccountedVec<(usize, u64)>,
    reservation_index: PositionIndex,
    seen: AccountedVec<u64>,
    seen_index: PositionIndex,
    duplicate: bool,
    phase: Phase,
    position: usize,
    retry: bool,
    choice: Option<Choice>,
    values: [Option<crate::statistics::ValueParts>; 2],
    last_diagnostic: Option<Diagnostic>,
}
impl<'a> Step<'a> {
    pub(crate) fn new(
        plan: &'a Plan,
        matching: &'a VectorMatching,
        operator: TokenKind,
        return_bool: bool,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            plan,
            matching,
            operator,
            return_bool,
            active: [
                AccountedVec::new(account, MemoryKind::Workspace),
                AccountedVec::new(account, MemoryKind::Workspace),
            ],
            active_index: [SignatureIndex::new(account), SignatureIndex::new(account)],
            duplicate_pairs: [None, None],
            reservations: AccountedVec::new(account, MemoryKind::Workspace),
            reservation_index: PositionIndex::new(account),
            seen: AccountedVec::new(account, MemoryKind::Workspace),
            seen_index: PositionIndex::new(account),
            duplicate: false,
            phase: Phase::StartLeft,
            position: 0,
            retry: false,
            choice: None,
            values: [None, None],
            last_diagnostic: None,
        }
    }

    pub(crate) fn receive(
        &mut self,
        sample: EvaluatedSample<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        match self.phase {
            Phase::Left | Phase::Right => {
                let side = usize::from(matches!(self.phase, Phase::Right));
                let row = self.plan.position(side, &sample, control, account)?;
                self.active[side].push(Active {
                    row,
                    kind: sample.value.kind_bit(),
                    reserved: false,
                });
            }
            Phase::WaitLeft | Phase::WaitRight => {
                let index = usize::from(matches!(self.phase, Phase::WaitRight));
                let operand = self.operand(index).expect("pending pair operand");
                if self.values[index].is_none() && sample.value.kind_bit() == operand.kind {
                    self.values[index] = Some(sample.into_parts());
                }
            }
            _ => unreachable!("binary phase consumes child"),
        }
        Ok(())
    }
    fn signature(&self, side: usize, active: Active) -> usize {
        self.plan.sides[side].signatures[active.row]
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
    fn set_ordinal(&self, operand: Operand) -> usize {
        operand.row
            + if operand.side == 0 {
                0
            } else {
                self.plan.sides[0].rows.len()
            }
    }
    fn record_seen(
        &mut self,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if self
            .seen_index
            .find(
                hash,
                |position| Ok(self.seen[position] == hash),
                control,
                account,
            )?
            .is_some()
        {
            self.duplicate = true;
        } else {
            let position = self.seen.len();
            self.seen.push(hash);
            self.seen_index.insert_new(
                hash,
                position,
                |prior| Ok(self.seen[prior]),
                control,
                account,
            )?;
        }
        Ok(())
    }
    fn labels(
        &self,
        operand: Operand,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<SampleLabels<'a>, Interrupted> {
        let labels = &self.plan.sides[operand.side].rows[operand.row].labels;
        Ok(if operand.fill.is_some() {
            SampleLabels::Owned(binary_labels::matched(
                labels,
                self.matching,
                control,
                account,
            )?)
        } else {
            SampleLabels::Borrowed(labels)
        })
    }
    fn result_labels(
        &self,
        cache: &mut Cache,
        operands: [&OwnedLabels; 2],
        rows: Option<[usize; 2]>,
        drop_name: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(usize, OwnedLabels), EvaluationError> {
        let (hash, position) = cache.position(
            &self.plan.sides,
            usize::from(self.swapped()),
            operands,
            rows,
            control,
            account,
        )?;
        if let Some(position) = position {
            return Ok((
                position,
                cache.entries[position].labels.copy_checked(
                    account,
                    MemoryKind::Workspace,
                    control,
                )?,
            ));
        }
        let key = if let Some(rows) = rows {
            CacheKey::Rows(rows)
        } else {
            let mut bytes = AccountedVec::new(account, MemoryKind::Workspace);
            for labels in operands {
                binary_labels::append(&mut bytes, labels, None, control, account)?;
            }
            CacheKey::Encoded(AccountedBox::new(
                bytes,
                &AllocationContext::new(account, MemoryKind::Workspace),
            ))
        };
        let labels = binary_labels::projected(
            operands[0],
            operands[1],
            self.operator,
            self.matching,
            drop_name,
            control,
            account,
        )?;
        let copy = labels.copy_checked(account, MemoryKind::Workspace, control)?;
        let position = cache.entries.len();
        cache.entries.push(CacheEntry { key, hash, labels });
        cache.index.insert_new(
            hash,
            position,
            |prior| Ok(cache.entries[prior].hash),
            control,
            account,
        )?;
        Ok((position, copy))
    }

    fn prepare_active(
        &mut self,
        side: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let active = &self.active[side];
        let signatures = &self.plan.sides[side].signatures;
        let index = &mut self.active_index[side];
        for position in 0..active.len() {
            control.check()?;
            account.work(1);
            let signature = signatures[active[position].row];
            let key_of = |prior: usize| signatures[active[prior].row];
            if let Some(prior) = index.find(signature, key_of, control, account)? {
                self.duplicate_pairs[side].get_or_insert((position, prior));
            } else {
                index.insert_new(
                    signature,
                    position,
                    self.plan.signature_count,
                    key_of,
                    control,
                    account,
                )?;
            }
        }
        Ok(())
    }

    fn first_active(
        &self,
        side: usize,
        signature: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<usize>, Interrupted> {
        self.active_index[side].find(
            signature,
            |position| self.signature(side, self.active[side][position]),
            control,
            account,
        )
    }

    fn reservation_position(
        &self,
        signature: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(usize, usize), Interrupted> {
        let many = usize::from(self.swapped());
        if let Some(position) = self.first_active(many, signature, control, account)? {
            return Ok((many, position));
        }
        Ok((
            1 - many,
            self.first_active(1 - many, signature, control, account)?
                .expect("chosen signature has an active row"),
        ))
    }

    fn reserve_pair(
        &mut self,
        signature: usize,
        hash: u64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let (reserved_side, reserved_position) =
            self.reservation_position(signature, control, account)?;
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
                    |position| Ok(self.reservations[position] == (signature, hash)),
                    control,
                    account,
                )?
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
                    Ok(reservation_hash(signature, hash))
                },
                control,
                account,
            )?;
        }
        self.active[reserved_side][reserved_position].reserved = true;
        Ok(())
    }
    fn reserved(
        &self,
        signature: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        let (side, position) = self.reservation_position(signature, control, account)?;
        Ok(self.active[side][position].reserved)
    }
    fn validate(
        &self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        if self.operator.is_set() {
            return Ok(());
        }
        let side = usize::from(!self.swapped());
        if let Some((position, previous)) = self.duplicate_pairs[side] {
            let active = &self.active[side][position];
            let previous = &self.active[side][previous];
            control.check()?;
            account.work(1);
            let row = &self.plan.sides[side].rows[active.row].labels;
            let prior = &self.plan.sides[side].rows[previous.row].labels;
            let group = binary_labels::matched(row, self.matching, control, account)?;
            let group = binary_labels::render(&group, control, account)?;
            let mut a = binary_labels::render(row, control, account)?;
            let mut b = binary_labels::render(prior, control, account)?;
            if binary_labels::compare(&a, &b, control, account)?.is_gt() {
                std::mem::swap(&mut a, &mut b);
            }
            let mut message = AccountedVec::new(account, MemoryKind::Workspace);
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
                append_bytes_checked(&mut message, bytes, account, control)?;
            }
            return Err(EvaluationError::Runtime(message));
        }
        Ok(())
    }
    fn present(
        &self,
        side: usize,
        signature: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        Ok(self
            .first_active(side, signature, control, account)?
            .is_some())
    }
    fn choose(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        loop {
            control.check()?;
            account.work(1);
            if self.operator.is_set() {
                let side = usize::from(self.retry);
                let Some(active) = self.active[side].get(self.position).copied() else {
                    if self.operator == TokenKind::LOR && !self.retry {
                        self.retry = true;
                        self.position = 0;
                        continue;
                    }
                    return Ok(false);
                };
                self.position += 1;
                let signature = self.signature(side, active);
                let present = if self.operator == TokenKind::LOR && !self.retry {
                    false
                } else {
                    self.present(1 - side, signature, control, account)?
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
                    kind: active.kind,
                    fill: None,
                }));
                return Ok(true);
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
                return Ok(false);
            };
            self.position += 1;
            let signature = self.signature(side, active);
            let own = Operand {
                side,
                row: active.row,
                kind: active.kind,
                fill: None,
            };
            let (left, right) = if self.retry {
                if self.reserved(signature, control, account)? {
                    continue;
                }
                let fake = Operand {
                    fill: self.matching.fill_left,
                    kind: 1,
                    ..own
                };
                (fake, own)
            } else {
                let matched = self
                    .first_active(one, signature, control, account)?
                    .map(|position| self.active[one][position]);
                let right = if let Some(other) = matched {
                    Operand {
                        side: one,
                        row: other.row,
                        kind: other.kind,
                        fill: None,
                    }
                } else if let Some(fill) = self.matching.fill_right {
                    Operand {
                        fill: Some(fill),
                        kind: 1,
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
            return Ok(true);
        }
    }
    pub(crate) fn advance(
        &mut self,
        options: EvaluationOptions,
        cache: &mut Cache,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Action<'a>, EvaluationError> {
        loop {
            control.check()?;
            account.work(1);
            match self.phase {
                Phase::StartLeft => {
                    self.phase = Phase::Left;
                    return Ok(Action::Child {
                        side: 0,
                        ordinal: None,
                    });
                }
                Phase::Left => self.phase = Phase::StartRight,
                Phase::StartRight => {
                    self.phase = Phase::Right;
                    return Ok(Action::Child {
                        side: 1,
                        ordinal: None,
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
                            self.prepare_active(side, control, account)?;
                        }
                    } else {
                        let one = usize::from(!self.swapped());
                        self.prepare_active(one, control, account)?;
                        self.validate(control, account)?;
                        self.prepare_active(1 - one, control, account)?;
                    }
                    self.phase = Phase::Pairs;
                }
                Phase::Pairs => {
                    let chosen = self.choose(control, account)?;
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
                        self.values[index] = Some(crate::statistics::ValueParts::new(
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
                            ordinal: Some(&self.plan.sides[operand.side].rows[operand.row].ordinal),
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
                    let (ordinal, labels, parts, drop_name, hash) =
                        match self.choice.expect("binary choice") {
                            Choice::Set(operand) => {
                                let descriptor = &self.plan.sides[operand.side].rows[operand.row];
                                control.check()?;
                                let labels = SampleLabels::Borrowed(&descriptor.labels);
                                let hash = label_hash::full(&labels, control, account)?;
                                (
                                    self.set_ordinal(operand),
                                    labels,
                                    value,
                                    descriptor.drop_name,
                                    hash,
                                )
                            }
                            Choice::Pair {
                                left,
                                right,
                                signature,
                            } => {
                                let other = self.values[1].take().expect("second replay value");
                                let (lhs, rhs) = if self.swapped() {
                                    (other, value)
                                } else {
                                    (value, other)
                                };
                                let pair = binary_value::evaluate(
                                    self.operator,
                                    lhs.value,
                                    rhs.value,
                                    control,
                                    account,
                                )?;
                                if pair.diagnostic.is_some() {
                                    self.last_diagnostic = pair.diagnostic;
                                }
                                let Some(mut value) = pair.value else {
                                    continue;
                                };
                                let rows = if left.fill.is_none() && right.fill.is_none() {
                                    let mut rows = [0; 2];
                                    rows[left.side] = left.row;
                                    rows[right.side] = right.row;
                                    Some(rows)
                                } else {
                                    None
                                };
                                let left = self.labels(left, control, account)?;
                                let right = self.labels(right, control, account)?;
                                let (ordinal, labels) = self.result_labels(
                                    cache,
                                    [left.as_ref(), right.as_ref()],
                                    rows,
                                    !options.delayed_name_removal && self.return_bool,
                                    control,
                                    account,
                                )?;
                                let labels = SampleLabels::Owned(labels);
                                let hash = label_hash::full(&labels, control, account)?;
                                self.reserve_pair(signature, hash, control, account)?;
                                if self.return_bool {
                                    value = OwnedValue::Float(f64::from(pair.keep));
                                } else if !pair.keep {
                                    continue;
                                }
                                drop((lhs.float_samples, rhs.float_samples));
                                (
                                    ordinal,
                                    labels,
                                    crate::statistics::ValueParts::new(value, account),
                                    self.return_bool,
                                    hash,
                                )
                            }
                        };
                    self.record_seen(hash, control, account)?;
                    return Ok(Action::Sample(EvaluatedSample {
                        ordinal,
                        labels,
                        float_samples: parts.float_samples,
                        value: parts.value,
                        drop_name,
                        source_time_ms: options.time_ms,
                        source_start_time_ms: 0,
                    }));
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
    use crate::{accounting::EngineAccounting, storage::LabelRef};

    fn labels(value: &[u8], account: &QueryAccounting) -> OwnedLabels {
        OwnedLabels::copy_from(
            &[LabelRef { name: b"id", value }],
            account,
            MemoryKind::Workspace,
        )
    }

    #[test]
    fn matching_signatures_borrow_bytes_after_complete_constructor_controls() {
        let mut costs = Vec::new();
        for count in [0, 1, 8] {
            for mode in 0..3 {
                for collapsed in [false, true] {
                    for reverse in [false, true] {
                        for width in [16, 4096] {
                            let engine = EngineAccounting::default();
                            let account = engine.query();
                            let control = Control::default();
                            let mut matching = VectorMatching::default();
                            if mode != 0 {
                                let mut names = AccountedVec::new(&account, MemoryKind::Workspace);
                                let mut name = AccountedVec::new(&account, MemoryKind::Workspace);
                                name.extend_from_slice(if mode == 1 { b"job" } else { b"id" });
                                names.push(name);
                                matching.labels = Some(names);
                                matching.on = mode == 1;
                            }
                            let sides = std::array::from_fn(|side| {
                                let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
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
                                    let labels = OwnedLabels::copy_from(
                                        &[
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
                                        ],
                                        &account,
                                        MemoryKind::Workspace,
                                    );
                                    let hash =
                                        label_hash::full(&labels, &control, &account).unwrap();
                                    rows.push(Descriptor {
                                        labels,
                                        hash,
                                        ordinal: position * 2 + 42,
                                        drop_name: false,
                                        first_order: physical,
                                        sources: 0..0,
                                        kinds: 1,
                                        heads: Default::default(),
                                    });
                                }
                                rows
                            });
                            let before = account.snapshot().memory[MemoryKind::Workspace as usize];
                            let [left, right] = sides;
                            let plan =
                                Plan::new(left, right, &matching, &control, &account).unwrap();
                            let after = account.snapshot().memory[MemoryKind::Workspace as usize];
                            let unique = mode == 0 || !collapsed;
                            assert_eq!(
                                plan.signature_count,
                                if unique {
                                    count
                                } else {
                                    usize::from(count != 0)
                                }
                            );
                            for (side, rows) in plan.sides.iter().enumerate() {
                                let expected = (0..count)
                                    .map(|physical| {
                                        if !unique {
                                            0
                                        } else if side == 0 {
                                            physical
                                        } else {
                                            count - physical - 1
                                        }
                                    })
                                    .collect::<Vec<_>>();
                                assert_eq!(&*rows.signatures, &expected);
                                for (physical, row) in rows.rows.iter().enumerate() {
                                    let position = if (side == 1) != reverse {
                                        count - physical - 1
                                    } else {
                                        physical
                                    };
                                    assert_eq!(row.ordinal, position * 2 + 42);
                                    assert_eq!(row.first_order, physical);
                                    assert_eq!(row.labels.0[2].value.len(), width);
                                }
                            }
                            let acquired = after.acquired - before.acquired;
                            costs.push((count, mode, collapsed, reverse, width, acquired));
                            eprintln!(
                                "matching-constructor count={count} mode={mode} collapsed={collapsed} reverse={reverse} width={width} acquired={acquired} retained={} prior_peak={} final_peak={}",
                                after.current - before.current,
                                before.peak,
                                after.peak
                            );
                            drop((plan, matching));
                            account.snapshot().assert_memory_released();
                        }
                    }
                }
            }
        }
        assert_eq!(costs.len(), 72);
        eprintln!("complete matching-constructor controls:72");
        assert!(
            costs.chunks_exact(2).all(|pair| pair[1].5 <= pair[0].5),
            "constructor acquisition must not copy selected byte width: {costs:?}"
        );
    }

    #[test]
    fn matching_signature_construction_cancels_and_releases_partial_owners() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let matching = VectorMatching::default();
        let inputs = || {
            std::array::from_fn(|_| {
                let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
                for position in 0..9 {
                    rows.push(Descriptor {
                        labels: labels(format!("{position:06}").as_bytes(), &account),
                        hash: 0,
                        ordinal: 9 - position,
                        drop_name: false,
                        first_order: position,
                        sources: 0..0,
                        kinds: 1,
                        heads: Default::default(),
                    });
                }
                rows
            })
        };
        let [left, right] = inputs();
        let before = account.snapshot().work;
        let plan = Plan::new(left, right, &matching, &Control::default(), &account).unwrap();
        let work = account.snapshot().work - before;
        assert_eq!(plan.signature_count, 9);
        drop(plan);
        assert!(work > 2);
        for remaining in [1, work / 2, work] {
            let [left, right] = inputs();
            let cancelled = Control::default();
            let result =
                crate::test_storage::interrupt_after_work(&account, &cancelled, remaining, || {
                    Plan::new(left, right, &matching, &cancelled, &account)
                });
            assert!(matches!(
                result,
                Err(EvaluationError::Interrupted(Interrupted::Cancelled))
            ));
            drop(result);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn matching_signature_ids_keep_mixed_views_and_reject_late_selected_fields() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut names = AccountedVec::new(&account, MemoryKind::Workspace);
        for name in [b"a", b"c"] {
            let mut field = AccountedVec::new(&account, MemoryKind::Workspace);
            field.extend_from_slice(name);
            names.push(field);
        }
        let matching = VectorMatching {
            on: true,
            labels: Some(names),
            ..Default::default()
        };
        let rows = |sources: &[&[LabelRef<'_>]]| {
            let mut rows = AccountedVec::new(&account, MemoryKind::Workspace);
            for (position, fields) in sources.iter().enumerate() {
                rows.push(Descriptor {
                    labels: OwnedLabels::copy_from(fields, &account, MemoryKind::Workspace),
                    hash: 0,
                    ordinal: position,
                    drop_name: false,
                    first_order: position,
                    sources: 0..0,
                    kinds: 1,
                    heads: Default::default(),
                });
            }
            rows
        };
        let base = [
            LabelRef {
                name: b"a",
                value: b"",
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
        let plan = Plan::new(left, right, &matching, &control, &account).unwrap();
        assert_eq!(plan.signature_count, 3);
        assert_eq!(&*plan.sides[0].signatures, &[0, 0, 1]);
        assert_eq!(&*plan.sides[1].signatures, &[0, 2, 0]);
        drop(plan);
        let bytes = vec![b'x'; crate::label_encoding::FIELD_BOUNDARY];
        let invalid = [
            base[0],
            LabelRef {
                name: b"c",
                value: &bytes,
            },
        ];
        let result = Plan::new(
            rows(&[&base]),
            rows(&[&base, &invalid]),
            &matching,
            &control,
            &account,
        );
        assert!(matches!(result, Err(EvaluationError::Runtime(ref message))
            if &**message == crate::label_encoding::TOO_LONG.as_bytes()));
        drop((result, matching));
        account.snapshot().assert_memory_released();
    }
}
