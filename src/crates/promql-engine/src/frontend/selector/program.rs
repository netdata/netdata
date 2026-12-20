// SPDX-License-Identifier: GPL-3.0-or-later
// Preserve Prometheus FastRegexMatcher's observable optimization order; see NOTICE.
use std::collections::{HashMap, HashSet};

use super::{
    AllocationContext, Buffer, Failure, GoRegex, Work, normalization, runes, string,
    syntax::{self, FOLD_CASE, Id, Op, Tree},
};
use crate::base::accounting::{MemoryKind, MemoryLease};
use crate::frontend::quote::decode_rune;
use crate::frontend::regex::buffer;
use crate::storage::Interrupted;

const SET_THRESHOLD: usize = 256;
const MAP_THRESHOLD: usize = 16;

fn table_bytes<T>(capacity: usize) -> u64 {
    if capacity == 0 {
        return 0;
    }
    // Public usable capacity cannot expose bucket layout or hidden growth peaks.
    capacity
        .checked_mul(size_of::<T>() + 1)
        .and_then(|bytes| bytes.checked_add(16))
        .expect("regex table estimate overflow") as u64
}
fn table_owner(context: Option<&AllocationContext>) -> Option<MemoryLease> {
    context.map(|context| context.with_kind(MemoryKind::RegexEstimate).hold(0))
}

#[derive(Debug)]
struct ByteSet {
    values: HashSet<Buffer<u8>>,
    estimate: Option<MemoryLease>,
}
impl ByteSet {
    fn from_values(
        values: impl IntoIterator<Item = Buffer<u8>>,
        normalize: bool,
        work: Work<'_>,
    ) -> Result<Self, Interrupted> {
        work.step(0)?;
        let mut result = Self {
            values: HashSet::new(),
            estimate: table_owner(work.context),
        };
        for value in values {
            work.step(1)?;
            let value = if normalize {
                normalization::normalized_lower(&value, work)?
            } else {
                value
            };
            result.values.insert(value);
            if let Some(estimate) = &mut result.estimate {
                estimate.resize(table_bytes::<Buffer<u8>>(result.values.capacity()));
            }
            work.step(0)?;
        }
        Ok(result)
    }
    fn is_empty(&self) -> bool {
        self.values.is_empty()
    }
    fn contains(&self, value: &[u8], work: Work<'_>) -> Result<bool, Interrupted> {
        work.step(0)?;
        let result = self.values.contains(value);
        work.step(0)?;
        Ok(result)
    }
}

#[derive(Debug)]
struct ByteMap {
    values: HashMap<Buffer<u8>, Buffer<usize>>,
    estimate: Option<MemoryLease>,
}
impl ByteMap {
    fn new(context: Option<&AllocationContext>) -> Self {
        Self {
            values: HashMap::new(),
            estimate: table_owner(context),
        }
    }
    fn push(&mut self, key: Buffer<u8>, value: usize, work: Work<'_>) -> Result<(), Interrupted> {
        work.step(0)?;
        let context = work.context;
        self.values
            .entry(key)
            .or_insert_with(|| Buffer::new_in(context))
            .push(value);
        if let Some(estimate) = &mut self.estimate {
            estimate.resize(table_bytes::<(Buffer<u8>, Buffer<usize>)>(
                self.values.capacity(),
            ));
        }
        work.step(0)?;
        Ok(())
    }
    fn is_empty(&self) -> bool {
        self.values.is_empty()
    }
    fn get(&self, key: &[u8], work: Work<'_>) -> Result<Option<&Buffer<usize>>, Interrupted> {
        work.step(0)?;
        let result = self.values.get(key);
        work.step(0)?;
        Ok(result)
    }
}

fn sensitive(tree: &Tree, id: Id) -> bool {
    tree.nodes[id].flags & FOLD_CASE == 0
}

fn clear_capture(tree: &mut Tree, id: Id, work: Work<'_>) -> Result<(), Interrupted> {
    while tree.nodes[id].op == Op::Capture {
        work.step(1)?;
        tree.nodes[id] = tree.nodes[tree.nodes[id].children[0]].copy(work)?;
    }
    Ok(())
}

fn clear_anchors(tree: &mut Tree, id: Id, work: Work<'_>) -> Result<(), Interrupted> {
    work.step(0)?;
    let node = &tree.nodes[id];
    if node.op == Op::Alternate || node.children.is_empty() {
        return Ok(());
    }
    if node.children.len() == 1
        && matches!(tree.nodes[node.children[0]].op, Op::BeginText | Op::EndText)
    {
        tree.nodes[id].op = Op::Empty;
        tree.nodes[id].children.clear();
        return Ok(());
    }
    let mut children = work.elements(&tree.nodes[id].children)?;
    if tree.nodes[children[0]].op == Op::BeginText {
        work.discard_prefix(&mut children, 1)?;
    }
    if children
        .last()
        .is_some_and(|&child| tree.nodes[child].op == Op::EndText)
    {
        children.pop();
    }
    tree.nodes[id].children = children;
    Ok(())
}

#[derive(Debug)]
struct Set {
    values: Buffer<Buffer<u8>>,
    sensitive: bool,
}

enum SetFrame {
    Visit(Id, Buffer<u8>),
    Alternate {
        children: Buffer<Id>,
        base: Buffer<u8>,
        index: usize,
        values: Buffer<Buffer<u8>>,
        sensitive: Option<bool>,
    },
    Concat {
        children: Buffer<Id>,
        child: usize,
        prefixes: Buffer<Buffer<u8>>,
        prefix: usize,
        values: Buffer<Buffer<u8>>,
        sensitive: Option<bool>,
    },
}

fn append_set(
    values: &mut Buffer<Buffer<u8>>,
    sensitivity: &mut Option<bool>,
    found: Option<Set>,
    work: Work<'_>,
) -> Result<bool, Interrupted> {
    let Some(found) = found else {
        return Ok(false);
    };
    if values.len() + found.values.len() > SET_THRESHOLD
        || sensitivity.is_some_and(|s| s != found.sensitive)
    {
        return Ok(false);
    }
    *sensitivity = Some(found.sensitive);
    work.extend_iter(values, found.values)?;
    Ok(true)
}

fn find_set(tree: &mut Tree, id: Id, work: Work<'_>) -> Result<Option<Set>, Interrupted> {
    work.step(0)?;
    let context = work.context.cloned();
    let mut frames =
        buffer![context.as_ref(); SetFrame::Visit(id, Buffer::new_in(context.as_ref()))];
    let mut results = Buffer::<Option<Set>>::new_in(context.as_ref());
    while let Some(frame) = frames.pop() {
        work.step(1)?;
        match frame {
            SetFrame::Visit(id, base) => {
                clear_capture(tree, id, work)?;
                let node = &tree.nodes[id];
                match node.op {
                    Op::Literal => {
                        let mut value = base;
                        work.extend(&mut value, &runes::text(&node.runes, work)?)?;
                        results.push(Some(Set {
                            values: buffer![context.as_ref(); value],
                            sensitive: sensitive(tree, id),
                        }));
                    }
                    Op::Empty if !base.is_empty() => results.push(Some(Set {
                        values: buffer![context.as_ref(); base],
                        sensitive: sensitive(tree, id),
                    })),
                    Op::Class
                        if !node.class.is_empty()
                            && work.fold(node.class.iter(), 0u64, |sum, &(lo, hi)| {
                                sum + u64::from(hi - lo) + 1
                            })? <= SET_THRESHOLD as u64 =>
                    {
                        let mut values = Buffer::new_in(context.as_ref());
                        for &(lo, hi) in &node.class {
                            work.step(1)?;
                            for rune in lo..=hi {
                                work.step(1)?;
                                let mut value = work.copy(&base)?;
                                work.extend(&mut value, &runes::text(&[rune], work)?)?;
                                values.push(value);
                            }
                        }
                        results.push(Some(Set {
                            values,
                            sensitive: sensitive(tree, id),
                        }));
                    }
                    Op::Alternate if !node.children.is_empty() => {
                        let children = work.elements(&node.children)?;
                        let first = children[0];
                        frames.push(SetFrame::Alternate {
                            children,
                            base: work.copy(&base)?,
                            index: 0,
                            values: Buffer::new_in(context.as_ref()),
                            sensitive: None,
                        });
                        frames.push(SetFrame::Visit(first, base));
                    }
                    Op::Concat if !node.children.is_empty() => {
                        let children = work.elements(&node.children)?;
                        for &child in &children {
                            work.step(1)?;
                            clear_capture(tree, child, work)?;
                        }
                        let first = children[0];
                        frames.push(SetFrame::Concat {
                            children,
                            child: 0,
                            prefixes: buffer![context.as_ref(); work.copy(&base)?],
                            prefix: 0,
                            values: Buffer::new_in(context.as_ref()),
                            sensitive: None,
                        });
                        frames.push(SetFrame::Visit(first, base));
                    }
                    _ => results.push(None),
                }
            }
            SetFrame::Alternate {
                children,
                base,
                index,
                mut values,
                mut sensitive,
            } => {
                if !append_set(&mut values, &mut sensitive, results.pop().unwrap(), work)? {
                    results.push(None);
                } else if index + 1 == children.len() {
                    results.push(Some(Set {
                        values,
                        sensitive: sensitive.unwrap(),
                    }));
                } else {
                    let next = children[index + 1];
                    frames.push(SetFrame::Alternate {
                        children,
                        base: work.copy(&base)?,
                        index: index + 1,
                        values,
                        sensitive,
                    });
                    frames.push(SetFrame::Visit(next, base));
                }
            }
            SetFrame::Concat {
                children,
                mut child,
                mut prefixes,
                mut prefix,
                mut values,
                mut sensitive,
            } => {
                if !append_set(&mut values, &mut sensitive, results.pop().unwrap(), work)? {
                    results.push(None);
                    continue;
                }
                prefix += 1;
                if prefix == prefixes.len() {
                    child += 1;
                    if child == children.len() {
                        results.push(Some(Set {
                            values,
                            sensitive: sensitive.unwrap(),
                        }));
                        continue;
                    }
                    prefixes = values;
                    values = Buffer::new_in(context.as_ref());
                    prefix = 0;
                }
                let next = children[child];
                let base = work.copy(&prefixes[prefix])?;
                frames.push(SetFrame::Concat {
                    children,
                    child,
                    prefixes,
                    prefix,
                    values,
                    sensitive,
                });
                frames.push(SetFrame::Visit(next, base));
            }
        }
    }
    Ok(results.pop().unwrap())
}

fn is_any(tree: &Tree, id: Id) -> bool {
    let node = &tree.nodes[id];
    node.op == Op::Star && tree.nodes[node.children[0]].op == Op::Any
}

fn optimize_contains(tree: &mut Tree, work: Work<'_>) -> Result<(), Interrupted> {
    work.step(0)?;
    let context = work.context.cloned();
    let root = tree.root;
    if tree.nodes[root].op != Op::Alternate || tree.nodes[root].children.len() < 2 {
        return Ok(());
    }
    let alternatives = work.elements(&tree.nodes[root].children)?;
    let mut literals = Buffer::new_in(context.as_ref());
    for &alternative in &alternatives {
        work.step(1)?;
        let node = &tree.nodes[alternative];
        if node.op != Op::Concat
            || node.children.len() != 3
            || !is_any(tree, node.children[0])
            || !is_any(tree, node.children[2])
            || tree.nodes[node.children[1]].op != Op::Literal
            || !sensitive(tree, node.children[1])
        {
            return Ok(());
        }
        literals.push(node.children[1]);
    }
    let mut alternate = tree.nodes[root].copy(work)?;
    alternate.flags = 0;
    alternate.children = literals;
    let middle = tree.nodes.len();
    tree.nodes.push(alternate);
    let mut wildcard = tree.nodes[tree.nodes[alternatives[0]].children[0]].copy(work)?;
    let mut any = tree.nodes[wildcard.children[0]].copy(work)?;
    any.flags = 0;
    let any_id = tree.nodes.len();
    tree.nodes.push(any);
    wildcard.flags = syntax::PERL | syntax::DOT_NL;
    wildcard.children = buffer![context.as_ref(); any_id];
    let first = tree.nodes.len();
    tree.nodes.push(wildcard.copy(work)?);
    let last = tree.nodes.len();
    tree.nodes.push(wildcard);
    tree.nodes[root].op = Op::Concat;
    tree.nodes[root].flags = 0;
    tree.nodes[root].children = buffer![context.as_ref(); first, middle, last];
    Ok(())
}

#[derive(Debug)]
enum Matcher {
    True,
    Empty,
    NoNewline,
    NonEmpty(bool),
    OptionalRune(bool),
    Equal(Buffer<u8>, bool),
    Or(Buffer<usize>),
    Prefix {
        value: Buffer<u8>,
        sensitive: bool,
        right: usize,
    },
    Suffix {
        value: Buffer<u8>,
        sensitive: bool,
        left: usize,
    },
    Contains {
        values: Buffer<Buffer<u8>>,
        left: Option<usize>,
        right: Option<usize>,
    },
    Map {
        values: ByteSet,
        prefixes: ByteMap,
        min_prefix: usize,
        sensitive: bool,
    },
}

#[derive(Debug, Default)]
struct Plans {
    nodes: Buffer<Matcher>,
}

impl Plans {
    fn add(&mut self, matcher: Matcher) -> usize {
        let id = self.nodes.len();
        self.nodes.push(matcher);
        id
    }

    fn multi(
        &mut self,
        values: Buffer<Buffer<u8>>,
        sensitive: bool,
        work: Work<'_>,
    ) -> Result<usize, Interrupted> {
        work.step(0)?;
        if values.len() < MAP_THRESHOLD {
            let mut nodes = work.buffer();
            for value in values {
                work.step(1)?;
                nodes.push(self.add(Matcher::Equal(value, sensitive)));
            }
            Ok(self.add(Matcher::Or(nodes)))
        } else {
            Ok(self.add(Matcher::Map {
                values: ByteSet::from_values(values, !sensitive, work)?,
                prefixes: ByteMap::new(work.context),
                min_prefix: 0,
                sensitive,
            }))
        }
    }

    fn optimize_or(&mut self, root: usize, work: Work<'_>) -> Result<usize, Interrupted> {
        work.step(0)?;
        let context = work.context.cloned();
        let Matcher::Or(children) = &self.nodes[root] else {
            return Ok(root);
        };
        let mut pending = work.collect(children.iter().rev().copied())?;
        let mut values = Buffer::new_in(context.as_ref());
        let mut prefixes = Buffer::new_in(context.as_ref());
        let mut sensitivity = None;
        let mut min_prefix = usize::MAX;
        while let Some(id) = pending.pop() {
            work.step(1)?;
            let (sensitive, value, prefix) = match &self.nodes[id] {
                Matcher::Or(children) => {
                    work.extend_iter(&mut pending, children.iter().rev().copied())?;
                    continue;
                }
                Matcher::Equal(value, sensitive) => (*sensitive, value, false),
                Matcher::Prefix {
                    value, sensitive, ..
                } => (*sensitive, value, true),
                _ => return Ok(root),
            };
            if sensitivity.is_some_and(|s| s != sensitive) {
                return Ok(root);
            }
            sensitivity = Some(sensitive);
            if prefix {
                min_prefix = min_prefix.min(value.len());
                prefixes.push((work.copy(value)?, id));
            } else {
                values.push(work.copy(value)?);
            }
        }
        if values.len() + prefixes.len() < MAP_THRESHOLD {
            return Ok(root);
        }
        let sensitive = sensitivity.unwrap();
        let mut prefix_map = ByteMap::new(context.as_ref());
        for (value, id) in prefixes {
            work.step(1)?;
            let key = &value[..min_prefix];
            let key = if sensitive {
                work.copy(key)?
            } else {
                normalization::lower(key, work)?
            };
            prefix_map.push(key, id, work)?;
        }
        let min_prefix = if prefix_map.is_empty() { 0 } else { min_prefix };
        Ok(self.add(Matcher::Map {
            values: ByteSet::from_values(values, !sensitive, work)?,
            prefixes: prefix_map,
            min_prefix,
            sensitive,
        }))
    }
}

enum PlanFrame {
    Visit(Id),
    Or(usize),
    Concat {
        id: Id,
        left: Option<Id>,
        right: Option<Id>,
    },
    Fallback {
        values: Buffer<Buffer<u8>>,
        sensitive: bool,
        left: Option<usize>,
        right: Option<usize>,
        prefix: bool,
    },
}

fn combine(
    plans: &mut Plans,
    set: Set,
    left: Option<usize>,
    right: Option<usize>,
    work: Work<'_>,
) -> Result<Option<usize>, Interrupted> {
    if set.values.is_empty() {
        return Ok(None);
    }
    Ok(match (left, right) {
        (None, None) => {
            let mut children = work.buffer();
            for value in set.values {
                work.step(1)?;
                children.push(plans.add(Matcher::Equal(value, set.sensitive)));
            }
            Some(plans.add(Matcher::Or(children)))
        }
        (None, Some(right)) if set.values.len() == 1 => Some(plans.add(Matcher::Prefix {
            value: set.values.into_iter().next().unwrap(),
            sensitive: set.sensitive,
            right,
        })),
        (Some(left), None) if set.values.len() == 1 => Some(plans.add(Matcher::Suffix {
            value: set.values.into_iter().next().unwrap(),
            sensitive: set.sensitive,
            left,
        })),
        _ if set.sensitive => Some(plans.add(Matcher::Contains {
            values: set.values,
            left,
            right,
        })),
        _ => None,
    })
}

fn from_tree(
    tree: &mut Tree,
    plans: &mut Plans,
    work: Work<'_>,
) -> Result<Option<usize>, Interrupted> {
    work.step(0)?;
    let context = work.context.cloned();
    let mut frames = buffer![context.as_ref(); PlanFrame::Visit(tree.root)];
    let mut results = Buffer::<Option<usize>>::new_in(context.as_ref());
    while let Some(frame) = frames.pop() {
        work.step(1)?;
        match frame {
            PlanFrame::Visit(id) => {
                clear_capture(tree, id, work)?;
                let node = &tree.nodes[id];
                let plan = match node.op {
                    Op::Empty => Some(Matcher::Empty),
                    Op::Literal => Some(Matcher::Equal(
                        runes::text(&node.runes, work)?,
                        sensitive(tree, id),
                    )),
                    Op::Star | Op::Plus | Op::Quest
                        if matches!(tree.nodes[node.children[0]].op, Op::Any | Op::AnyNotNL) =>
                    {
                        let newline = tree.nodes[node.children[0]].op == Op::Any;
                        Some(match node.op {
                            Op::Star if newline => Matcher::True,
                            Op::Star => Matcher::NoNewline,
                            Op::Plus => Matcher::NonEmpty(newline),
                            _ => Matcher::OptionalRune(newline),
                        })
                    }
                    Op::Alternate => {
                        frames.push(PlanFrame::Or(node.children.len()));
                        work.extend_iter(
                            &mut frames,
                            node.children.iter().rev().copied().map(PlanFrame::Visit),
                        )?;
                        continue;
                    }
                    Op::Concat => {
                        let mut children = work.elements(&node.children)?;
                        for &child in &children {
                            work.step(1)?;
                            clear_capture(tree, child, work)?;
                        }
                        if children.is_empty() {
                            results.push(Some(plans.add(Matcher::Empty)));
                            continue;
                        }
                        if children.len() == 1 {
                            frames.push(PlanFrame::Visit(children[0]));
                            continue;
                        }
                        let wildcard =
                            |id: Id| matches!(tree.nodes[id].op, Op::Star | Op::Plus | Op::Quest);
                        let left = if wildcard(children[0]) {
                            let first = children[0];
                            work.discard_prefix(&mut children, 1)?;
                            Some(first)
                        } else {
                            None
                        };
                        let right = children.last().copied().filter(|&id| wildcard(id));
                        if right.is_some() {
                            children.pop();
                        }
                        tree.nodes[id].children = children;
                        frames.push(PlanFrame::Concat { id, left, right });
                        if let Some(right) = right {
                            frames.push(PlanFrame::Visit(right));
                        }
                        if let Some(left) = left {
                            frames.push(PlanFrame::Visit(left));
                        }
                        continue;
                    }
                    _ => None,
                };
                results.push(plan.map(|plan| plans.add(plan)));
            }
            PlanFrame::Or(count) => {
                let begin = results.len() - count;
                let children = work.split(&mut results, begin)?;
                let mut values = work.buffer();
                let mut complete = true;
                for child in children {
                    work.step(1)?;
                    if let Some(child) = child {
                        values.push(child);
                    } else {
                        complete = false;
                        break;
                    }
                }
                results.push(complete.then(|| plans.add(Matcher::Or(values))));
            }
            PlanFrame::Concat { id, left, right } => {
                let right_plan = right.map(|_| results.pop().unwrap());
                let left_plan = left.map(|_| results.pop().unwrap());
                if left_plan == Some(None) || right_plan == Some(None) {
                    results.push(None);
                    continue;
                }
                let left = left_plan.flatten();
                let right = right_plan.flatten();
                if let Some(set) = find_set(tree, id, work)?.filter(|set| !set.values.is_empty()) {
                    results.push(combine(plans, set, left, right, work)?);
                    continue;
                }
                let children = &tree.nodes[id].children;
                if children.len() == 2 {
                    let prefix = right.is_none() && tree.nodes[children[0]].op == Op::Literal;
                    let suffix =
                        !prefix && left.is_none() && tree.nodes[children[1]].op == Op::Literal;
                    if prefix || suffix {
                        let literal = children[usize::from(suffix)];
                        let other = children[usize::from(prefix)];
                        frames.push(PlanFrame::Fallback {
                            values: buffer![context.as_ref(); runes::text(&tree.nodes[literal].runes,work)?],
                            sensitive: sensitive(tree, literal),
                            left,
                            right,
                            prefix,
                        });
                        frames.push(PlanFrame::Visit(other));
                        continue;
                    }
                }
                results.push(None);
            }
            PlanFrame::Fallback {
                values,
                sensitive,
                left,
                right,
                prefix,
            } => {
                let other = results.pop().unwrap();
                results.push(if let Some(other) = other {
                    combine(
                        plans,
                        Set { values, sensitive },
                        if prefix { left } else { Some(other) },
                        if prefix { Some(other) } else { right },
                        work,
                    )?
                } else {
                    None
                });
            }
        }
    }
    match results.pop().unwrap() {
        Some(id) => Ok(Some(plans.optimize_or(id, work)?)),
        None => Ok(None),
    }
}

fn prefix_fold(
    subject: &[u8],
    prefix: &[u8],
    work: Work<'_>,
) -> Result<Option<usize>, Interrupted> {
    work.step(0)?;
    let (mut position, mut pattern) = (0, 0);
    while pattern < prefix.len() {
        work.step(1)?;
        if position == subject.len() {
            return Ok(None);
        }
        let (a, aw) = decode_rune(&subject[position..]);
        let (b, bw) = decode_rune(&prefix[pattern..]);
        if runes::min_fold(a as u32) != runes::min_fold(b as u32) {
            return Ok(None);
        }
        position += aw;
        pattern += bw;
    }
    Ok(Some(position))
}

fn equal_fold(a: &[u8], b: &[u8], work: Work<'_>) -> Result<bool, Interrupted> {
    Ok(prefix_fold(a, b, work)? == Some(a.len()))
}

fn suffix_fold(
    subject: &[u8],
    suffix: &[u8],
    work: Work<'_>,
) -> Result<Option<usize>, Interrupted> {
    work.step(0)?;
    fn last(input: &[u8]) -> (i32, usize) {
        if input.is_empty() {
            return (0xfffd, 0);
        }
        let begin = input.len().saturating_sub(4);
        for position in begin..input.len() {
            let (rune, width) = decode_rune(&input[position..]);
            if width == input.len() - position && (width > 1 || position + 1 == input.len()) {
                return (rune, width);
            }
        }
        unreachable!()
    }
    let (mut position, mut pattern) = (subject.len(), suffix.len());
    while pattern > 0 {
        work.step(1)?;
        if position == 0 {
            return Ok(None);
        }
        let (a, aw) = last(&subject[..position]);
        let (b, bw) = last(&suffix[..pattern]);
        if runes::min_fold(a as u32) != runes::min_fold(b as u32) {
            return Ok(None);
        }
        position -= aw;
        pattern -= bw;
    }
    Ok(Some(subject.len() - position))
}

fn index(subject: &[u8], value: &[u8], work: Work<'_>) -> Result<Option<usize>, Interrupted> {
    work.find(subject, value)
}

enum Eval {
    Visit(usize, usize, usize),
    Or(usize, usize, usize, usize),
    Contains(usize, usize, usize, usize, usize),
}

enum Resume {
    Retry(Eval),
    And(usize, usize, usize),
}

impl Plans {
    fn matches(&self, root: usize, subject: &[u8], work: Work<'_>) -> Result<bool, Interrupted> {
        work.step(0)?;
        let context = work.context.cloned();
        let mut action = Eval::Visit(root, 0, subject.len());
        let mut resumes = Buffer::new_in(context.as_ref());
        loop {
            work.step(1)?;
            let value = match action {
                Eval::Visit(id, begin, end) => {
                    let value = &subject[begin..end];
                    match &self.nodes[id] {
                        Matcher::True => true,
                        Matcher::Empty => value.is_empty(),
                        Matcher::NoNewline => !work.contains(value, b'\n')?,
                        Matcher::NonEmpty(newline) => {
                            !value.is_empty() && (*newline || !work.contains(value, b'\n')?)
                        }
                        Matcher::OptionalRune(newline) => {
                            let (rune, width) = decode_rune(value);
                            if rune == 0xfffd {
                                width == value.len()
                            } else {
                                width == value.len() && (*newline || value.first() != Some(&b'\n'))
                            }
                        }
                        Matcher::Equal(expected, sensitive) => {
                            if *sensitive {
                                work.equal(expected, value)?
                            } else {
                                equal_fold(value, expected, work)?
                            }
                        }
                        Matcher::Or(_) => {
                            action = Eval::Or(id, 0, begin, end);
                            continue;
                        }
                        Matcher::Prefix {
                            value: expected,
                            sensitive,
                            right,
                        } => {
                            let width = if *sensitive {
                                work.starts(value, expected)?.then_some(expected.len())
                            } else {
                                prefix_fold(value, expected, work)?
                            };
                            if let Some(width) = width {
                                action = Eval::Visit(*right, begin + width, end);
                                continue;
                            }
                            false
                        }
                        Matcher::Suffix {
                            value: expected,
                            sensitive,
                            left,
                        } => {
                            let width = if *sensitive {
                                work.ends(value, expected)?.then_some(expected.len())
                            } else {
                                suffix_fold(value, expected, work)?
                            };
                            if let Some(width) = width {
                                action = Eval::Visit(*left, begin, end - width);
                                continue;
                            }
                            false
                        }
                        Matcher::Contains { .. } => {
                            action = Eval::Contains(id, 0, 0, begin, end);
                            continue;
                        }
                        Matcher::Map {
                            values,
                            prefixes,
                            min_prefix,
                            sensitive,
                        } => {
                            let matched = !values.is_empty() && {
                                let normalized = if !*sensitive {
                                    Some(normalization::normalized_lower(value, work)?)
                                } else {
                                    None
                                };
                                values.contains(normalized.as_deref().unwrap_or(value), work)?
                            };
                            if matched {
                                true
                            } else if *min_prefix > 0 && value.len() >= *min_prefix {
                                let prefix = &value[..*min_prefix];
                                let normalized = if !*sensitive {
                                    Some(normalization::normalized_lower(prefix, work)?)
                                } else {
                                    None
                                };
                                if let Some(children) =
                                    prefixes.get(normalized.as_deref().unwrap_or(prefix), work)?
                                {
                                    // The map stores full prefix matcher IDs, including their right-hand conditions.
                                    for &child in children[1..].iter().rev() {
                                        work.step(1)?;
                                        resumes.push(Resume::Retry(Eval::Visit(child, begin, end)));
                                    }
                                    action = Eval::Visit(children[0], begin, end);
                                    continue;
                                }
                                false
                            } else {
                                false
                            }
                        }
                    }
                }
                Eval::Or(id, index, begin, end) => {
                    let Matcher::Or(children) = &self.nodes[id] else {
                        unreachable!()
                    };
                    if index == children.len() {
                        false
                    } else {
                        resumes.push(Resume::Retry(Eval::Or(id, index + 1, begin, end)));
                        action = Eval::Visit(children[index], begin, end);
                        continue;
                    }
                }
                Eval::Contains(id, mut which, mut start, begin, end) => {
                    let Matcher::Contains {
                        values,
                        left,
                        right,
                    } = &self.nodes[id]
                    else {
                        unreachable!()
                    };
                    let mut found = None;
                    while which < values.len() {
                        work.step(1)?;
                        let value = &values[which];
                        let position = match (left, right) {
                            (Some(_), Some(_)) if start <= end - begin => {
                                index(&subject[begin + start..end], value, work)?
                                    .map(|position| start + position)
                            }
                            (Some(_), None) => work
                                .ends(&subject[begin..end], value)?
                                .then_some(end - begin - value.len().min(end - begin)),
                            (None, Some(_)) => {
                                work.starts(&subject[begin..end], value)?.then_some(0)
                            }
                            _ => None,
                        };
                        if let Some(position) = position {
                            let retry = if left.is_some() && right.is_some() {
                                (which, position + 1)
                            } else {
                                (which + 1, 0)
                            };
                            resumes.push(Resume::Retry(Eval::Contains(
                                id, retry.0, retry.1, begin, end,
                            )));
                            if let Some(left) = left {
                                if let Some(right) = right {
                                    resumes.push(Resume::And(
                                        *right,
                                        begin + position + value.len(),
                                        end,
                                    ));
                                }
                                found = Some(Eval::Visit(*left, begin, begin + position));
                            } else if let Some(right) = right {
                                found = Some(Eval::Visit(*right, begin + value.len(), end));
                            }
                            break;
                        }
                        which += 1;
                        start = 0;
                    }
                    if let Some(found) = found {
                        action = found;
                        continue;
                    }
                    false
                }
            };
            let mut next = None;
            while let Some(resume) = resumes.pop() {
                work.step(1)?;
                match resume {
                    Resume::Retry(retry) if !value => {
                        next = Some(retry);
                        break;
                    }
                    Resume::And(id, begin, end) if value => {
                        next = Some(Eval::Visit(id, begin, end));
                        break;
                    }
                    _ => {}
                }
            }
            if let Some(next) = next {
                action = next;
            } else {
                return Ok(value);
            }
        }
    }
}

#[derive(Debug)]
pub struct Program {
    plans: Plans,
    matcher: Option<usize>,
    regex: Option<GoRegex>,
    prefix: Buffer<u8>,
    suffix: Buffer<u8>,
    contains: Buffer<Buffer<u8>>,
    insensitive_prefix: bool,
    equality: Option<Buffer<u8>>,
}

impl Program {
    pub fn compile(pattern: &[u8], work: Work<'_>) -> Result<Self, Failure<Buffer<u8>>> {
        work.step(0)?;
        let context = work.context.cloned();
        let mut program = Self {
            plans: Plans {
                nodes: Buffer::new_in(context.as_ref()),
            },
            matcher: None,
            regex: None,
            prefix: Buffer::new_in(context.as_ref()),
            suffix: Buffer::new_in(context.as_ref()),
            contains: Buffer::new_in(context.as_ref()),
            insensitive_prefix: false,
            equality: None,
        };
        let mut literals = work.buffer();
        let mut begin = 0;
        for (index, &byte) in pattern.iter().enumerate() {
            work.step(1)?;
            if byte == b'|' {
                literals.push(work.copy(&pattern[begin..index])?);
                begin = index + 1;
            }
        }
        literals.push(work.copy(&pattern[begin..])?);
        let mut plain = true;
        for value in &literals {
            work.step(1)?;
            if work.any(value.iter(), |byte| b"\\.+*?()|[]{}^$".contains(byte))? {
                plain = false;
                break;
            }
        }
        if plain {
            program.matcher = Some(program.plans.multi(literals, true, work)?);
            return Ok(program);
        }
        let mut tree = super::syntax_result(
            syntax::parse_in(pattern, syntax::PERL | syntax::DOT_NL, work),
            work,
        )?;
        optimize_contains(&mut tree, work)?;
        program.regex = Some(GoRegex::compile_anchored_work(
            &string::canonical(&tree, work)?,
            work,
            false,
        )?);
        let root = tree.root;
        clear_capture(&mut tree, root, work)?;
        if tree.nodes[root].op == Op::Concat {
            let mut children = work.elements(&tree.nodes[root].children)?;
            for &child in &children {
                work.step(1)?;
                clear_capture(&mut tree, child, work)?;
            }
            if children
                .first()
                .is_some_and(|&id| tree.nodes[id].op == Op::BeginText)
            {
                work.discard_prefix(&mut children, 1)?;
            }
            if children
                .last()
                .is_some_and(|&id| tree.nodes[id].op == Op::EndText)
            {
                children.pop();
            }
            if let Some(&first) = children
                .first()
                .filter(|&&id| tree.nodes[id].op == Op::Literal)
            {
                program.prefix = runes::text(&tree.nodes[first].runes, work)?;
                program.insensitive_prefix = !sensitive(&tree, first);
            }
            if let Some(&last) = children
                .last()
                .filter(|&&id| tree.nodes[id].op == Op::Literal && sensitive(&tree, id))
            {
                program.suffix = runes::text(&tree.nodes[last].runes, work)?;
            }
            for &id in children
                .iter()
                .skip(1)
                .take(children.len().saturating_sub(2))
            {
                work.step(1)?;
                if tree.nodes[id].op == Op::Literal && sensitive(&tree, id) {
                    program
                        .contains
                        .push(runes::text(&tree.nodes[id].runes, work)?);
                }
            }
        }
        clear_anchors(&mut tree, root, work)?;
        if let Some(set) = find_set(&mut tree, root, work)?.filter(|set| !set.values.is_empty()) {
            if set.sensitive && set.values.len() == 1 {
                program.equality = Some(work.copy(&set.values[0])?);
            }
            if set.values.len() > 1 {
                program.matcher = Some(program.plans.multi(set.values, set.sensitive, work)?);
            }
        }
        if program.matcher.is_none() {
            let children = &tree.nodes[root].children;
            let simple = tree.nodes[root].op == Op::Concat
                && children.len() >= 3
                && children.len() % 2 == 1
                && !work.any(children.iter().enumerate(), |(i, &id)| {
                    if i % 2 == 0 {
                        !is_any(&tree, id)
                    } else {
                        !(tree.nodes[id].op == Op::Literal && sensitive(&tree, id))
                    }
                })?;
            if simple {
                program.matcher = Some(program.plans.add(Matcher::True));
            } else {
                clear_anchors(&mut tree, root, work)?;
                program.matcher = from_tree(&mut tree, &mut program.plans, work)?;
            }
        }
        Ok(program)
    }

    pub fn matches(&self, value: &[u8], work: Work<'_>) -> Result<bool, Interrupted> {
        work.step(0)?;
        if let Some(equality) = &self.equality {
            return work.equal(value, equality);
        }
        let regex = || self.regex.as_ref().unwrap().matches_work(value, work);
        if self.prefix.is_empty()
            && self.suffix.is_empty()
            && self.contains.is_empty()
            && let Some(matcher) = self.matcher
        {
            return self.plans.matches(matcher, value, work);
        }
        if self.insensitive_prefix && !self.prefix.is_empty() {
            return Ok(prefix_fold(value, &self.prefix, work)?.is_some() && regex()?);
        }
        if !work.starts(value, &self.prefix)? || !work.ends(value, &self.suffix)? {
            return Ok(false);
        }
        let mut offset = 0;
        for contains in &self.contains {
            work.step(1)?;
            let Some(position) = index(&value[offset..], contains, work)? else {
                return Ok(false);
            };
            offset += position + contains.len();
        }
        match self.matcher {
            Some(matcher) => self.plans.matches(matcher, value, work),
            None => regex(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn selector_backend_keeps_only_implicit_capture_storage() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let context = AllocationContext::new(&compiled, MemoryKind::Compiled);
        let searched = engine.query();
        let scratch = AllocationContext::new(&searched, MemoryKind::Workspace);
        let mut compact = true;
        let mut checks = 0;
        for (pattern, subjects) in [
            (
                b"(?P<x>a[^0-9]+c)".as_slice(),
                [
                    (b"a\xffbc".as_slice(), true),
                    (b"a\xff9c", false),
                    (b"", false),
                ]
                .as_slice(),
            ),
            (
                b"(a){0}(b+)".as_slice(),
                [(b"bbb".as_slice(), true), (b"ab", false), (b"", false)].as_slice(),
            ),
            (
                b"(a?)*".as_slice(),
                [(b"".as_slice(), true), (b"aaa", true), (b"b", false)].as_slice(),
            ),
            (
                b"((a*)*)".as_slice(),
                [(b"".as_slice(), true), (b"aaa", true), (b"ab", false)].as_slice(),
            ),
            (
                b"(?P<x>a+)|(?P<x>b+)".as_slice(),
                [(b"aaa".as_slice(), true), (b"bbb", true), (b"ab", false)].as_slice(),
            ),
            (
                b"^a((b))c$".as_slice(),
                [(b"abc".as_slice(), true), (b"ab", false), (b"", false)].as_slice(),
            ),
            (
                b"([a-c]){2,5}".as_slice(),
                [(b"abc".as_slice(), true), (b"a", false), (b"abcdef", false)].as_slice(),
            ),
        ] {
            let selector = Program::compile(pattern, Work::new(Some(&context), None)).unwrap();
            if pattern == b"(?P<x>a[^0-9]+c)" {
                assert!(selector.matcher.is_none(), "witness must use VM fallback");
            }
            let regex = selector.regex.as_ref().expect("capture-bearing backend");
            let full = GoRegex::compile_label_replace_in(pattern, Some(&context)).unwrap();
            assert_eq!(regex.names(), full.names());
            assert_eq!(&*regex.prefix, &*full.prefix);
            let retained = compiled.snapshot();
            for &(subject, expected) in subjects {
                assert_eq!(
                    selector.matches(subject, Work::new(Some(&scratch), None)),
                    Ok(expected)
                );
                assert_eq!(
                    regex.matches_work(subject, Work::new(Some(&scratch), None)),
                    Ok(expected)
                );
                assert_eq!(full.captures(subject).is_some(), expected);
                assert_eq!(compiled.snapshot(), retained);
                searched.snapshot().assert_memory_released();
                checks += 1;
            }
            let slots = regex.program.create_captures().slots().len();
            let full_slots = full.program.create_captures().slots().len();
            let cache = regex.program.create_cache().memory_usage();
            let full_cache = full.program.create_cache().memory_usage();
            let states = regex.program.get_nfa().states().len();
            let full_states = full.program.get_nfa().states().len();
            println!(
                "{{\"selector_backend_slots\":{slots},\"full_backend_slots\":{full_slots},\"selector_cache_bytes\":{cache},\"full_cache_bytes\":{full_cache},\"selector_states\":{states},\"full_states\":{full_states}}}"
            );
            assert!(full_slots > 2);
            compact &= slots == 2 && cache < full_cache && states < full_states;
        }
        assert_eq!(checks, 21);
        drop(scratch);
        drop(searched);
        drop(context);
        drop(compiled);
        engine.snapshot().assert_memory_released();
        assert!(
            compact,
            "selector backend retained unused explicit capture groups"
        );
    }

    #[test]
    fn folded_and_contains_matcher_walks_are_cooperative() {
        use crate::{
            storage::{Control, Interrupted},
            testing::test_storage::interrupt_during,
        };
        let input = vec![b'a'; 400_000];
        for stage in ["prefix", "suffix", "equal", "contains", "newline"] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let control = Control::default();
            let work = Work::new(Some(&context), Some(&control));
            let result = interrupt_during(&account, &control, || -> Result<(), Interrupted> {
                match stage {
                    "prefix" => {
                        prefix_fold(&input, &input, work)?;
                    }
                    "suffix" => {
                        suffix_fold(&input, &input, work)?;
                    }
                    "equal" => {
                        equal_fold(&input, &input, work)?;
                    }
                    "contains" => {
                        index(&input, b"z", work)?;
                    }
                    "newline" => {
                        let plans = Plans {
                            nodes: buffer![None; Matcher::NoNewline],
                        };
                        plans.matches(0, &input, work)?;
                    }
                    _ => unreachable!(),
                }
                Ok(())
            });
            assert_eq!(result, Err(Interrupted::Cancelled), "{stage}");
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn prefix_table_keys_retry_growth_and_normalization_use_separate_owners() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let context = AllocationContext::new(&compiled, MemoryKind::Compiled);
        let mut plans = Plans {
            nodes: Buffer::new_in(Some(&context)),
        };
        let mut children = Buffer::new_in(Some(&context));
        for index in 0..64 {
            let right = plans.add(Matcher::Equal(
                Buffer::from_slice_in(format!("tail{index}").as_bytes(), Some(&context)),
                false,
            ));
            children.push(plans.add(Matcher::Prefix {
                value: Buffer::from_slice_in(b"P", Some(&context)),
                sensitive: false,
                right,
            }));
        }
        let root = plans.add(Matcher::Or(children));
        let root = plans
            .optimize_or(root, Work::new(Some(&context), None))
            .unwrap();
        let Matcher::Map { prefixes, .. } = &plans.nodes[root] else {
            panic!("expected prefix table")
        };
        assert_eq!(prefixes.values.len(), 1);
        assert_eq!(
            prefixes
                .get(b"p", Work::new(Some(&context), None))
                .unwrap()
                .unwrap()
                .len(),
            64
        );
        let retained = compiled.snapshot();
        assert!(retained.memory[MemoryKind::RegexEstimate as usize].current > 0);
        let search = engine.query();
        let scratch = AllocationContext::new(&search, MemoryKind::Workspace);
        assert!(
            plans
                .matches(root, b"pTAIL63", Work::new(Some(&scratch), None))
                .unwrap()
        );
        assert!(
            !plans
                .matches(root, b"pother", Work::new(Some(&scratch), None))
                .unwrap()
        );
        let observed = search.snapshot();
        assert!(
            observed.memory[MemoryKind::Workspace as usize].peak
                >= (63 * size_of::<Resume>()) as u64
        );
        observed.assert_memory_released();
        assert_eq!(compiled.snapshot(), retained);
        drop(plans);

        let mut plans = Plans {
            nodes: Buffer::new_in(Some(&context)),
        };
        let alternatives = Buffer::from_iter_in(
            (0..20).map(|index| {
                Buffer::from_slice_in(format!("\u{fb03}x{index}").as_bytes(), Some(&context))
            }),
            Some(&context),
        );
        let root = plans
            .multi(alternatives, false, Work::new(Some(&context), None))
            .unwrap();
        let retained = compiled.snapshot();
        assert!(
            plans
                .matches(
                    root,
                    "\u{fb03}X17".as_bytes(),
                    Work::new(Some(&scratch), None)
                )
                .unwrap()
        );
        assert!(
            !plans
                .matches(
                    root,
                    "\u{fb03}Xmissing".as_bytes(),
                    Work::new(Some(&scratch), None)
                )
                .unwrap()
        );
        assert_eq!(compiled.snapshot(), retained);
        search.snapshot().assert_memory_released();
        drop(plans);
        engine.snapshot().assert_memory_released_with_queries(2);
    }
}
