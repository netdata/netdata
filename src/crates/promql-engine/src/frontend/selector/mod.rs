// SPDX-License-Identifier: GPL-3.0-or-later
// Prometheus label-selector matching over the Go-compatible regex. It keeps the observable optimization order of
// FastRegexMatcher; see NOTICE.
use std::collections::{HashMap, HashSet};

use super::regex::{
    GoRegex, find, runes, string,
    syntax::{self, FOLD_CASE, Id, Op, Tree},
};
use crate::frontend::quote::decode_rune;

mod normalization;
mod normalization_data;

#[cfg(feature = "fixtures")]
pub fn inspect_normalization(input: &[u8]) -> (Vec<u8>, Vec<u8>) {
    (
        normalization::normalized_lower(input),
        normalization::lower(input),
    )
}

const SET_THRESHOLD: usize = 256;
const MAP_THRESHOLD: usize = 16;

fn value_set(values: Vec<Vec<u8>>, sensitive: bool) -> HashSet<Vec<u8>> {
    if sensitive {
        values.into_iter().collect()
    } else {
        values
            .iter()
            .map(|value| normalization::normalized_lower(value))
            .collect()
    }
}

fn sensitive(tree: &Tree, id: Id) -> bool {
    tree.nodes[id].flags & FOLD_CASE == 0
}

fn clear_capture(tree: &mut Tree, id: Id) {
    while tree.nodes[id].op == Op::Capture {
        tree.nodes[id] = tree.nodes[tree.nodes[id].children[0]].clone();
    }
}

fn clear_anchors(tree: &mut Tree, id: Id) {
    let node = &tree.nodes[id];
    if node.op == Op::Alternate || node.children.is_empty() {
        return;
    }
    if node.children.len() == 1
        && matches!(tree.nodes[node.children[0]].op, Op::BeginText | Op::EndText)
    {
        tree.nodes[id].op = Op::Empty;
        tree.nodes[id].children.clear();
        return;
    }
    let mut children = tree.nodes[id].children.to_vec();
    if tree.nodes[children[0]].op == Op::BeginText {
        children.drain(..1);
    }
    if children
        .last()
        .is_some_and(|&child| tree.nodes[child].op == Op::EndText)
    {
        children.pop();
    }
    tree.nodes[id].children = children;
}

#[derive(Debug)]
struct Set {
    values: Vec<Vec<u8>>,
    sensitive: bool,
}

enum SetFrame {
    Visit(Id, Vec<u8>),
    Alternate {
        children: Vec<Id>,
        base: Vec<u8>,
        index: usize,
        values: Vec<Vec<u8>>,
        sensitive: Option<bool>,
    },
    Concat {
        children: Vec<Id>,
        child: usize,
        prefixes: Vec<Vec<u8>>,
        prefix: usize,
        values: Vec<Vec<u8>>,
        sensitive: Option<bool>,
    },
}

fn append_set(
    values: &mut Vec<Vec<u8>>,
    sensitivity: &mut Option<bool>,
    found: Option<Set>,
) -> bool {
    let Some(found) = found else {
        return false;
    };
    if values.len() + found.values.len() > SET_THRESHOLD
        || sensitivity.is_some_and(|s| s != found.sensitive)
    {
        return false;
    }
    *sensitivity = Some(found.sensitive);
    values.extend(found.values);
    true
}

fn find_set(tree: &mut Tree, id: Id) -> Option<Set> {
    let mut frames = vec![SetFrame::Visit(id, Vec::new())];
    let mut results = Vec::<Option<Set>>::new();
    while let Some(frame) = frames.pop() {
        match frame {
            SetFrame::Visit(id, base) => {
                clear_capture(tree, id);
                let node = &tree.nodes[id];
                match node.op {
                    Op::Literal => {
                        let mut value = base;
                        value.extend_from_slice(&runes::text(&node.runes));
                        results.push(Some(Set {
                            values: vec![value],
                            sensitive: sensitive(tree, id),
                        }));
                    }
                    Op::Empty if !base.is_empty() => results.push(Some(Set {
                        values: vec![base],
                        sensitive: sensitive(tree, id),
                    })),
                    Op::Class
                        if !node.class.is_empty()
                            && node
                                .class
                                .iter()
                                .fold(0u64, |sum, &(lo, hi)| sum + u64::from(hi - lo) + 1)
                                <= SET_THRESHOLD as u64 =>
                    {
                        let mut values = Vec::new();
                        for &(lo, hi) in &node.class {
                            for rune in lo..=hi {
                                let mut value = base.to_vec();
                                value.extend_from_slice(&runes::text(&[rune]));
                                values.push(value);
                            }
                        }
                        results.push(Some(Set {
                            values,
                            sensitive: sensitive(tree, id),
                        }));
                    }
                    Op::Alternate if !node.children.is_empty() => {
                        let children = node.children.to_vec();
                        let first = children[0];
                        frames.push(SetFrame::Alternate {
                            children,
                            base: base.to_vec(),
                            index: 0,
                            values: Vec::new(),
                            sensitive: None,
                        });
                        frames.push(SetFrame::Visit(first, base));
                    }
                    Op::Concat if !node.children.is_empty() => {
                        let children = node.children.to_vec();
                        for &child in &children {
                            clear_capture(tree, child);
                        }
                        let first = children[0];
                        frames.push(SetFrame::Concat {
                            children,
                            child: 0,
                            prefixes: vec![base.to_vec()],
                            prefix: 0,
                            values: Vec::new(),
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
                if !append_set(&mut values, &mut sensitive, results.pop().unwrap()) {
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
                        base: base.to_vec(),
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
                if !append_set(&mut values, &mut sensitive, results.pop().unwrap()) {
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
                    values = Vec::new();
                    prefix = 0;
                }
                let next = children[child];
                let base = prefixes[prefix].to_vec();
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
    results.pop().unwrap()
}

fn is_any(tree: &Tree, id: Id) -> bool {
    let node = &tree.nodes[id];
    node.op == Op::Star && tree.nodes[node.children[0]].op == Op::Any
}

fn optimize_contains(tree: &mut Tree) {
    let root = tree.root;
    if tree.nodes[root].op != Op::Alternate || tree.nodes[root].children.len() < 2 {
        return;
    }
    let alternatives = tree.nodes[root].children.to_vec();
    let mut literals = Vec::new();
    for &alternative in &alternatives {
        let node = &tree.nodes[alternative];
        if node.op != Op::Concat
            || node.children.len() != 3
            || !is_any(tree, node.children[0])
            || !is_any(tree, node.children[2])
            || tree.nodes[node.children[1]].op != Op::Literal
            || !sensitive(tree, node.children[1])
        {
            return;
        }
        literals.push(node.children[1]);
    }
    let mut alternate = tree.nodes[root].clone();
    alternate.flags = 0;
    alternate.children = literals;
    let middle = tree.nodes.len();
    tree.nodes.push(alternate);
    let mut wildcard = tree.nodes[tree.nodes[alternatives[0]].children[0]].clone();
    let mut any = tree.nodes[wildcard.children[0]].clone();
    any.flags = 0;
    let any_id = tree.nodes.len();
    tree.nodes.push(any);
    wildcard.flags = syntax::PERL | syntax::DOT_NL;
    wildcard.children = vec![any_id];
    let first = tree.nodes.len();
    tree.nodes.push(wildcard.clone());
    let last = tree.nodes.len();
    tree.nodes.push(wildcard);
    tree.nodes[root].op = Op::Concat;
    tree.nodes[root].flags = 0;
    tree.nodes[root].children = vec![first, middle, last];
}

#[derive(Debug)]
enum Matcher {
    True,
    Empty,
    NoNewline,
    NonEmpty(bool),
    OptionalRune(bool),
    Equal(Vec<u8>, bool),
    Or(Vec<usize>),
    Prefix {
        value: Vec<u8>,
        sensitive: bool,
        right: usize,
    },
    Suffix {
        value: Vec<u8>,
        sensitive: bool,
        left: usize,
    },
    Contains {
        values: Vec<Vec<u8>>,
        left: Option<usize>,
        right: Option<usize>,
    },
    Map {
        values: HashSet<Vec<u8>>,
        prefixes: HashMap<Vec<u8>, Vec<usize>>,
        min_prefix: usize,
        sensitive: bool,
    },
}

#[derive(Debug, Default)]
struct Plans {
    nodes: Vec<Matcher>,
}

impl Plans {
    fn add(&mut self, matcher: Matcher) -> usize {
        let id = self.nodes.len();
        self.nodes.push(matcher);
        id
    }

    fn multi(&mut self, values: Vec<Vec<u8>>, sensitive: bool) -> usize {
        if values.len() < MAP_THRESHOLD {
            let mut nodes = Vec::new();
            for value in values {
                nodes.push(self.add(Matcher::Equal(value, sensitive)));
            }
            self.add(Matcher::Or(nodes))
        } else {
            self.add(Matcher::Map {
                values: value_set(values, sensitive),
                prefixes: HashMap::new(),
                min_prefix: 0,
                sensitive,
            })
        }
    }

    fn optimize_or(&mut self, root: usize) -> usize {
        let Matcher::Or(children) = &self.nodes[root] else {
            return root;
        };
        let mut pending = children.iter().rev().copied().collect::<Vec<_>>();
        let mut values = Vec::new();
        let mut prefixes = Vec::new();
        let mut sensitivity = None;
        let mut min_prefix = usize::MAX;
        while let Some(id) = pending.pop() {
            let (sensitive, value, prefix) = match &self.nodes[id] {
                Matcher::Or(children) => {
                    pending.extend(children.iter().rev().copied());
                    continue;
                }
                Matcher::Equal(value, sensitive) => (*sensitive, value, false),
                Matcher::Prefix {
                    value, sensitive, ..
                } => (*sensitive, value, true),
                _ => return root,
            };
            if sensitivity.is_some_and(|s| s != sensitive) {
                return root;
            }
            sensitivity = Some(sensitive);
            if prefix {
                min_prefix = min_prefix.min(value.len());
                prefixes.push((value.to_vec(), id));
            } else {
                values.push(value.to_vec());
            }
        }
        if values.len() + prefixes.len() < MAP_THRESHOLD {
            return root;
        }
        let sensitive = sensitivity.unwrap();
        let mut prefix_map = HashMap::<_, Vec<_>>::new();
        for (value, id) in prefixes {
            let key = &value[..min_prefix];
            let key = if sensitive {
                key.to_vec()
            } else {
                normalization::lower(key)
            };
            prefix_map.entry(key).or_default().push(id);
        }
        let min_prefix = if prefix_map.is_empty() { 0 } else { min_prefix };
        self.add(Matcher::Map {
            values: value_set(values, sensitive),
            prefixes: prefix_map,
            min_prefix,
            sensitive,
        })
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
        values: Vec<Vec<u8>>,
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
) -> Option<usize> {
    if set.values.is_empty() {
        return None;
    }
    match (left, right) {
        (None, None) => {
            let mut children = Vec::new();
            for value in set.values {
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
    }
}

fn from_tree(tree: &mut Tree, plans: &mut Plans) -> Option<usize> {
    let mut frames = vec![PlanFrame::Visit(tree.root)];
    let mut results = Vec::<Option<usize>>::new();
    while let Some(frame) = frames.pop() {
        match frame {
            PlanFrame::Visit(id) => {
                clear_capture(tree, id);
                let node = &tree.nodes[id];
                let plan = match node.op {
                    Op::Empty => Some(Matcher::Empty),
                    Op::Literal => Some(Matcher::Equal(
                        runes::text(&node.runes),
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
                        frames.extend(node.children.iter().rev().copied().map(PlanFrame::Visit));
                        continue;
                    }
                    Op::Concat => {
                        let mut children = node.children.to_vec();
                        for &child in &children {
                            clear_capture(tree, child);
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
                            children.drain(..1);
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
                let children: Option<Vec<_>> = results.split_off(begin).into_iter().collect();
                results.push(children.map(|children| plans.add(Matcher::Or(children))));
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
                if let Some(set) = find_set(tree, id).filter(|set| !set.values.is_empty()) {
                    results.push(combine(plans, set, left, right));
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
                            values: vec![runes::text(&tree.nodes[literal].runes)],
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
                results.push(other.and_then(|other| {
                    combine(
                        plans,
                        Set { values, sensitive },
                        if prefix { left } else { Some(other) },
                        if prefix { Some(other) } else { right },
                    )
                }));
            }
        }
    }
    results.pop().unwrap().map(|id| plans.optimize_or(id))
}

fn prefix_fold(subject: &[u8], prefix: &[u8]) -> Option<usize> {
    let (mut position, mut pattern) = (0, 0);
    while pattern < prefix.len() {
        if position == subject.len() {
            return None;
        }
        let (a, aw) = decode_rune(&subject[position..]);
        let (b, bw) = decode_rune(&prefix[pattern..]);
        if runes::min_fold(a as u32) != runes::min_fold(b as u32) {
            return None;
        }
        position += aw;
        pattern += bw;
    }
    Some(position)
}

fn equal_fold(a: &[u8], b: &[u8]) -> bool {
    prefix_fold(a, b) == Some(a.len())
}

fn suffix_fold(subject: &[u8], suffix: &[u8]) -> Option<usize> {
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
        if position == 0 {
            return None;
        }
        let (a, aw) = last(&subject[..position]);
        let (b, bw) = last(&suffix[..pattern]);
        if runes::min_fold(a as u32) != runes::min_fold(b as u32) {
            return None;
        }
        position -= aw;
        pattern -= bw;
    }
    Some(subject.len() - position)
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
    fn matches(&self, root: usize, subject: &[u8]) -> bool {
        let mut action = Eval::Visit(root, 0, subject.len());
        let mut resumes = Vec::new();
        loop {
            let value = match action {
                Eval::Visit(id, begin, end) => {
                    let value = &subject[begin..end];
                    match &self.nodes[id] {
                        Matcher::True => true,
                        Matcher::Empty => value.is_empty(),
                        Matcher::NoNewline => !value.contains(&b'\n'),
                        Matcher::NonEmpty(newline) => {
                            !value.is_empty() && (*newline || !value.contains(&b'\n'))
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
                                expected == value
                            } else {
                                equal_fold(value, expected)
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
                                value.starts_with(expected).then_some(expected.len())
                            } else {
                                prefix_fold(value, expected)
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
                                value.ends_with(expected).then_some(expected.len())
                            } else {
                                suffix_fold(value, expected)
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
                                let normalized =
                                    (!*sensitive).then(|| normalization::normalized_lower(value));
                                values.contains(normalized.as_deref().unwrap_or(value))
                            };
                            if matched {
                                true
                            } else if *min_prefix > 0 && value.len() >= *min_prefix {
                                let prefix = &value[..*min_prefix];
                                let normalized =
                                    (!*sensitive).then(|| normalization::normalized_lower(prefix));
                                if let Some(children) =
                                    prefixes.get(normalized.as_deref().unwrap_or(prefix))
                                {
                                    // The map stores full prefix matcher IDs, including their right-hand conditions.
                                    for &child in children[1..].iter().rev() {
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
                        let value = &values[which];
                        let position = match (left, right) {
                            (Some(_), Some(_)) if start <= end - begin => {
                                find(&subject[begin + start..end], value)
                                    .map(|position| start + position)
                            }
                            (Some(_), None) => subject[begin..end]
                                .ends_with(value)
                                .then_some(end - begin - value.len().min(end - begin)),
                            (None, Some(_)) => subject[begin..end].starts_with(value).then_some(0),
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
                return value;
            }
        }
    }
}

/// A compiled regex of a label matcher: it matches the complete value.
#[derive(Debug)]
pub struct Selector {
    plans: Plans,
    matcher: Option<usize>,
    regex: Option<GoRegex>,
    prefix: Vec<u8>,
    suffix: Vec<u8>,
    contains: Vec<Vec<u8>>,
    insensitive_prefix: bool,
    equality: Option<Vec<u8>>,
}

impl Selector {
    pub fn compile(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        let mut selector = Self {
            plans: Plans::default(),
            matcher: None,
            regex: None,
            prefix: Vec::new(),
            suffix: Vec::new(),
            contains: Vec::new(),
            insensitive_prefix: false,
            equality: None,
        };
        let literals: Vec<_> = pattern
            .split(|&byte| byte == b'|')
            .map(<[u8]>::to_vec)
            .collect();
        if !literals
            .iter()
            .flatten()
            .any(|byte| b"\\.+*?()|[]{}^$".contains(byte))
        {
            selector.matcher = Some(selector.plans.multi(literals, true));
            return Ok(selector);
        }
        let mut tree =
            syntax::parse(pattern, syntax::PERL | syntax::DOT_NL).map_err(|error| error.bytes())?;
        optimize_contains(&mut tree);
        selector.regex = Some(GoRegex::compile_anchored(&string::canonical(&tree), false)?);
        let root = tree.root;
        clear_capture(&mut tree, root);
        if tree.nodes[root].op == Op::Concat {
            let mut children = tree.nodes[root].children.to_vec();
            for &child in &children {
                clear_capture(&mut tree, child);
            }
            if children
                .first()
                .is_some_and(|&id| tree.nodes[id].op == Op::BeginText)
            {
                children.drain(..1);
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
                selector.prefix = runes::text(&tree.nodes[first].runes);
                selector.insensitive_prefix = !sensitive(&tree, first);
            }
            if let Some(&last) = children
                .last()
                .filter(|&&id| tree.nodes[id].op == Op::Literal && sensitive(&tree, id))
            {
                selector.suffix = runes::text(&tree.nodes[last].runes);
            }
            for &id in children
                .iter()
                .skip(1)
                .take(children.len().saturating_sub(2))
            {
                if tree.nodes[id].op == Op::Literal && sensitive(&tree, id) {
                    selector.contains.push(runes::text(&tree.nodes[id].runes));
                }
            }
        }
        clear_anchors(&mut tree, root);
        if let Some(set) = find_set(&mut tree, root).filter(|set| !set.values.is_empty()) {
            if set.sensitive && set.values.len() == 1 {
                selector.equality = Some(set.values[0].clone());
            }
            if set.values.len() > 1 {
                selector.matcher = Some(selector.plans.multi(set.values, set.sensitive));
            }
        }
        if selector.matcher.is_none() {
            let children = &tree.nodes[root].children;
            let simple = tree.nodes[root].op == Op::Concat
                && children.len() >= 3
                && children.len() % 2 == 1
                && !children.iter().enumerate().any(|(i, &id)| {
                    if i % 2 == 0 {
                        !is_any(&tree, id)
                    } else {
                        !(tree.nodes[id].op == Op::Literal && sensitive(&tree, id))
                    }
                });
            if simple {
                selector.matcher = Some(selector.plans.add(Matcher::True));
            } else {
                clear_anchors(&mut tree, root);
                selector.matcher = from_tree(&mut tree, &mut selector.plans);
            }
        }
        Ok(selector)
    }

    pub fn matches(&self, value: &[u8]) -> bool {
        if let Some(equality) = &self.equality {
            return value == equality;
        }
        let regex = || self.regex.as_ref().unwrap().is_match(value);
        if self.prefix.is_empty()
            && self.suffix.is_empty()
            && self.contains.is_empty()
            && let Some(matcher) = self.matcher
        {
            return self.plans.matches(matcher, value);
        }
        if self.insensitive_prefix && !self.prefix.is_empty() {
            return prefix_fold(value, &self.prefix).is_some() && regex();
        }
        if !value.starts_with(&self.prefix) || !value.ends_with(&self.suffix) {
            return false;
        }
        let mut offset = 0;
        for contains in &self.contains {
            let Some(position) = find(&value[offset..], contains) else {
                return false;
            };
            offset += position + contains.len();
        }
        match self.matcher {
            Some(matcher) => self.plans.matches(matcher, value),
            None => regex(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn selector_backend_keeps_only_implicit_capture_storage() {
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
                b"(a){0}(b+)",
                &[(b"bbb", true), (b"ab", false), (b"", false)],
            ),
            (b"(a?)*", &[(b"", true), (b"aaa", true), (b"b", false)]),
            (b"((a*)*)", &[(b"", true), (b"aaa", true), (b"ab", false)]),
            (
                b"(?P<x>a+)|(?P<x>b+)",
                &[(b"aaa", true), (b"bbb", true), (b"ab", false)],
            ),
            (
                b"^a((b))c$",
                &[(b"abc", true), (b"ab", false), (b"", false)],
            ),
            (
                b"([a-c]){2,5}",
                &[(b"abc", true), (b"a", false), (b"abcdef", false)],
            ),
        ] {
            let selector = Selector::compile(pattern).unwrap();
            if pattern == b"(?P<x>a[^0-9]+c)" {
                assert!(selector.matcher.is_none(), "witness must use VM fallback");
            }
            let regex = selector.regex.as_ref().expect("capture-bearing backend");
            let full = GoRegex::compile_label_replace(pattern).unwrap();
            assert_eq!(regex.names(), full.names());
            assert_eq!(regex.prefix, full.prefix);
            for &(subject, expected) in subjects {
                assert_eq!(selector.matches(subject), expected);
                assert_eq!(regex.is_match(subject), expected);
                assert_eq!(full.captures(subject).is_some(), expected);
            }
            let slots = |regex: &GoRegex| regex.program.create_captures().slots().len();
            let cache = |regex: &GoRegex| regex.program.create_cache().memory_usage();
            let states = |regex: &GoRegex| regex.program.get_nfa().states().len();
            assert_eq!(slots(regex), 2);
            assert!(slots(&full) > 2);
            assert!(cache(regex) < cache(&full) && states(regex) < states(&full));
        }
    }

    #[test]
    fn selectors_match_complete_values_as_the_regex_does() {
        for (pattern, subjects) in [
            (
                b"(worker|db)-[0-9]+".as_slice(),
                [
                    (b"worker-17".as_slice(), true),
                    (b"db-7", true),
                    (b"worker-x", false),
                    (b"worker-17\n", false),
                    (b"", false),
                    (b"\xff", false),
                ]
                .as_slice(),
            ),
            (
                b"a[^0-9]+c",
                &[
                    (b"abc", true),
                    (b"a\nc", true),
                    (b"a9c", false),
                    (b"ac", false),
                    ("a\u{fffd}c".as_bytes(), true),
                    (b"a\xffbc", true),
                    (b"a\xff9c", false),
                ],
            ),
            (
                b"[a-c]*",
                &[
                    (b"abc", true),
                    (b"", true),
                    (b"d", false),
                    ("\u{e9}".as_bytes(), false),
                    (b"\xff", false),
                ],
            ),
        ] {
            let selector = Selector::compile(pattern).unwrap();
            let regex = GoRegex::compile_label_replace(pattern).unwrap();
            for &(subject, expected) in subjects {
                assert_eq!(
                    selector.matches(subject),
                    expected,
                    "{pattern:?} {subject:?}"
                );
                assert_eq!(regex.captures(subject).is_some(), expected);
            }
        }
        for pattern in [b"(".as_slice(), b"\xff+", b"(?P<x>a)["] {
            assert!(Selector::compile(pattern).is_err());
        }
    }

    #[test]
    fn prefix_table_groups_folded_prefixes_and_normalizes_values() {
        let mut plans = Plans::default();
        let mut children = Vec::new();
        for index in 0..64 {
            let right = plans.add(Matcher::Equal(format!("tail{index}").into_bytes(), false));
            children.push(plans.add(Matcher::Prefix {
                value: b"P".to_vec(),
                sensitive: false,
                right,
            }));
        }
        let root = plans.add(Matcher::Or(children));
        let root = plans.optimize_or(root);
        let Matcher::Map { prefixes, .. } = &plans.nodes[root] else {
            panic!("expected prefix table")
        };
        assert_eq!(prefixes.len(), 1);
        assert_eq!(prefixes[b"p".as_slice()].len(), 64);
        assert!(plans.matches(root, b"pTAIL63"));
        assert!(!plans.matches(root, b"pother"));

        let mut plans = Plans::default();
        let alternatives = (0..20).map(|index| format!("\u{fb03}x{index}").into_bytes());
        let root = plans.multi(alternatives.collect(), false);
        assert!(plans.matches(root, "\u{fb03}X17".as_bytes()));
        assert!(!plans.matches(root, "\u{fb03}Xmissing".as_bytes()));
        assert_eq!(
            normalization::normalized_lower("\u{fb03}A\u{301}".as_bytes()),
            "ffia\u{301}".as_bytes()
        );
    }
}
