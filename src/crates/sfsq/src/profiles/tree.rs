//! The call tree of one aggregate, or of two compared: stacks merged by
//! their common callers, root first, cut to a node budget.
//!
//! Pinned semantics:
//!
//! - **Shape**: a synthetic root named [`ROOT_NODE`] holds every stack.
//!   Stored stacks are leaf first; the tree walks them from the outermost
//!   caller down. A node is identified by its path of `(name, kind)` from
//!   the root, so one function called from two places is two nodes.
//! - **Values**: a node's `self` is the value of the stacks ending at it,
//!   its `total` the value of the stacks passing through it. With a
//!   baseline, each node carries both pairs; a node only one side holds
//!   has zeros on the other.
//! - **Budget**: a tree of more than `max_nodes` nodes keeps the nodes
//!   with the largest `max(current total, baseline total)`, never a node
//!   without its parent; each parent's dropped children fold into one
//!   child named [`OTHER_NODE`] (empty kind) carrying their summed totals
//!   as its self and total. The fold nodes count into the budget, so the
//!   output never exceeds `max_nodes` (never less than the root and one
//!   fold node). Every parent's total still equals its self plus its
//!   children's totals, and the root total is exact.
//! - **Order**: parents before children, depth first; children by current
//!   total descending, then name, then kind (a fold node after a real node
//!   it ties with). The output is the same for the same aggregates
//!   whatever their map iteration order.
//!
//! Sums saturate at the `i64` range, as the aggregate's do.

use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap};

use super::aggregate::{Aggregate, UNKNOWN_FRAME};

/// The name of the synthetic root node.
pub const ROOT_NODE: &str = "all";
/// The name of the node holding a parent's dropped children.
pub const OTHER_NODE: &str = "other";

/// A call tree in columnar form: one entry per node in every array,
/// parents before children (depth-first pre-order), node 0 the root.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Tree {
    /// The string table of `name` and `kind`.
    pub names: Vec<String>,
    /// Per node: its function name, an index into `names`.
    pub name: Vec<u32>,
    /// Per node: its frame kind, an index into `names`.
    pub kind: Vec<u32>,
    /// Per node: its parent's index; `-1` for the root.
    pub parent: Vec<i32>,
    /// Per node: the value of the stacks ending at it.
    pub self_value: Vec<i64>,
    /// Per node: the value of the stacks passing through it.
    pub total_value: Vec<i64>,
    /// The baseline's `self_value`; `None` without a baseline.
    pub baseline_self: Option<Vec<i64>>,
    /// The baseline's `total_value`; `None` without a baseline.
    pub baseline_total: Option<Vec<i64>>,
}

impl Tree {
    /// The number of nodes (at least the root).
    pub fn len(&self) -> usize {
        self.name.len()
    }

    /// Never: a tree holds at least its root.
    pub fn is_empty(&self) -> bool {
        self.name.is_empty()
    }
}

/// The two values of a node on one side of a comparison.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
struct Values {
    own: i64,
    total: i64,
}

impl Values {
    fn add(&mut self, other: Values) {
        self.own = self.own.saturating_add(other.own);
        self.total = self.total.saturating_add(other.total);
    }
}

/// One node of the full, uncut tree.
struct Node<'a> {
    name: &'a str,
    kind: &'a str,
    parent: Option<usize>,
    children: Vec<usize>,
    current: Values,
    baseline: Values,
}

/// Which side of a comparison an aggregate is.
#[derive(Clone, Copy)]
enum Side {
    Current,
    Baseline,
}

impl Node<'_> {
    fn side(&mut self, side: Side) -> &mut Values {
        match side {
            Side::Current => &mut self.current,
            Side::Baseline => &mut self.baseline,
        }
    }

    /// What the budget ranks a node by.
    fn weight(&self) -> i64 {
        self.current.total.max(self.baseline.total)
    }
}

/// The full tree under construction: nodes found by `(parent, name, kind)`.
struct Builder<'a> {
    nodes: Vec<Node<'a>>,
    index: HashMap<(usize, &'a str, &'a str), usize>,
}

impl<'a> Builder<'a> {
    fn new() -> Self {
        Self {
            nodes: vec![Node {
                name: ROOT_NODE,
                kind: "",
                parent: None,
                children: Vec::new(),
                current: Values::default(),
                baseline: Values::default(),
            }],
            index: HashMap::new(),
        }
    }

    fn child(&mut self, parent: usize, name: &'a str, kind: &'a str) -> usize {
        if let Some(&node) = self.index.get(&(parent, name, kind)) {
            return node;
        }
        let node = self.nodes.len();
        self.nodes.push(Node {
            name,
            kind,
            parent: Some(parent),
            children: Vec::new(),
            current: Values::default(),
            baseline: Values::default(),
        });
        self.nodes[parent].children.push(node);
        self.index.insert((parent, name, kind), node);
        node
    }

    /// Add every stack of `aggregate` on one side.
    fn add(&mut self, aggregate: &'a Aggregate, side: Side) {
        for (id, &value) in &aggregate.by_stack {
            let mut node = 0;
            let passing = Values {
                own: 0,
                total: value,
            };
            self.nodes[node].side(side).add(passing);
            match aggregate.stacks.get(id) {
                // Stored leaf first: walk from the outermost caller.
                Some(frames) => {
                    for frame in frames.iter().rev() {
                        node = self.child(node, &frame.name, &frame.kind);
                        self.nodes[node].side(side).add(passing);
                    }
                }
                // An aggregate resolves every id it sums; one that does
                // not still keeps its value in the tree.
                None => {
                    node = self.child(node, UNKNOWN_FRAME, "");
                    self.nodes[node].side(side).add(passing);
                }
            }
            self.nodes[node].side(side).add(Values {
                own: value,
                total: 0,
            });
        }
    }
}

/// Build the call tree of `current`, compared with `baseline` when given,
/// of at most `max_nodes` nodes. See the module docs for the pinned
/// semantics.
pub fn build_tree(current: &Aggregate, baseline: Option<&Aggregate>, max_nodes: usize) -> Tree {
    let mut builder = Builder::new();
    builder.add(current, Side::Current);
    if let Some(baseline) = baseline {
        builder.add(baseline, Side::Baseline);
    }
    let nodes = builder.nodes;
    let kept = keep(&nodes, max_nodes);

    let mut out = Output::new(baseline.is_some());
    // Depth first, parents before children: `(node, its parent's output
    // index)`, the next to emit on top.
    let mut pending: Vec<(Emit, i32)> = vec![(Emit::Node(0), -1)];
    while let Some((emit, parent)) = pending.pop() {
        let node = match emit {
            Emit::Other(values) => {
                out.push(OTHER_NODE, "", parent, values.0, values.1);
                continue;
            }
            Emit::Node(node) => node,
        };
        let at = out.push(
            nodes[node].name,
            nodes[node].kind,
            parent,
            nodes[node].current,
            nodes[node].baseline,
        );
        let mut children: Vec<Emit> = Vec::with_capacity(nodes[node].children.len());
        let mut folded: Option<(Values, Values)> = None;
        for &child in &nodes[node].children {
            if kept[child] {
                children.push(Emit::Node(child));
            } else {
                // A fold node is a leaf: what it holds is all its own.
                let (current, baseline) = folded.get_or_insert_with(Default::default);
                let total = nodes[child].current.total;
                current.add(Values { own: total, total });
                let total = nodes[child].baseline.total;
                baseline.add(Values { own: total, total });
            }
        }
        children.extend(folded.map(Emit::Other));
        let key = |emit: &Emit| match *emit {
            Emit::Node(n) => (
                Reverse(nodes[n].current.total),
                nodes[n].name,
                nodes[n].kind,
                false,
            ),
            Emit::Other((current, _)) => (Reverse(current.total), OTHER_NODE, "", true),
        };
        children.sort_unstable_by(|a, b| key(a).cmp(&key(b)));
        // Pushed in reverse, so the first child is emitted next.
        pending.extend(children.into_iter().rev().map(|child| (child, at)));
    }
    out.finish()
}

/// What the emission walks: a kept node, or a parent's fold node with its
/// current and baseline values.
enum Emit {
    Node(usize),
    Other((Values, Values)),
}

/// Which nodes the budget keeps. Nodes are taken best first from the root
/// down — a node becomes a candidate only once its parent is kept — by
/// weight, then name, kind and the order their parent was taken in, which
/// is the same for the same tree however it was built. The longest prefix
/// of that order that fits `max_nodes` together with its fold nodes is
/// kept.
fn keep(nodes: &[Node<'_>], max_nodes: usize) -> Vec<bool> {
    if nodes.len() <= max_nodes {
        return vec![true; nodes.len()];
    }
    type Candidate<'a> = (
        i64,
        Reverse<&'a str>,
        Reverse<&'a str>,
        Reverse<usize>,
        usize,
    );
    let candidate = |node: usize, parent_taken: usize| -> Candidate<'_> {
        (
            nodes[node].weight(),
            Reverse(nodes[node].name),
            Reverse(nodes[node].kind),
            Reverse(parent_taken),
            node,
        )
    };
    let mut heap: BinaryHeap<Candidate<'_>> = BinaryHeap::new();
    heap.push(candidate(0, 0));
    // After each take: the kept nodes with a dropped child, each of which
    // gets a fold node.
    let mut kept_children = vec![0usize; nodes.len()];
    let mut folds = 0usize;
    let mut order = Vec::new();
    let mut fitting = 0;
    while let Some((.., node)) = heap.pop() {
        let taken = order.len();
        order.push(node);
        if !nodes[node].children.is_empty() {
            folds += 1;
        }
        if let Some(parent) = nodes[node].parent {
            kept_children[parent] += 1;
            if kept_children[parent] == nodes[parent].children.len() {
                folds -= 1;
            }
        }
        if order.len() + folds <= max_nodes {
            fitting = order.len();
        }
        if order.len() >= max_nodes {
            break;
        }
        for &child in &nodes[node].children {
            heap.push(candidate(child, taken));
        }
    }
    // The root always stays, whatever the budget.
    let mut kept = vec![false; nodes.len()];
    for &node in &order[..fitting.max(1)] {
        kept[node] = true;
    }
    kept
}

/// The columnar tree under emission.
struct Output {
    strings: HashMap<String, u32>,
    tree: Tree,
}

impl Output {
    fn new(with_baseline: bool) -> Self {
        Self {
            strings: HashMap::new(),
            tree: Tree {
                names: Vec::new(),
                name: Vec::new(),
                kind: Vec::new(),
                parent: Vec::new(),
                self_value: Vec::new(),
                total_value: Vec::new(),
                baseline_self: with_baseline.then(Vec::new),
                baseline_total: with_baseline.then(Vec::new),
            },
        }
    }

    fn intern(&mut self, s: &str) -> u32 {
        if let Some(&at) = self.strings.get(s) {
            return at;
        }
        let at = self.tree.names.len() as u32;
        self.tree.names.push(s.to_string());
        self.strings.insert(s.to_string(), at);
        at
    }

    /// Append a node; returns its index.
    fn push(
        &mut self,
        name: &str,
        kind: &str,
        parent: i32,
        current: Values,
        baseline: Values,
    ) -> i32 {
        let at = self.tree.name.len() as i32;
        let (name, kind) = (self.intern(name), self.intern(kind));
        self.tree.name.push(name);
        self.tree.kind.push(kind);
        self.tree.parent.push(parent);
        self.tree.self_value.push(current.own);
        self.tree.total_value.push(current.total);
        if let Some(column) = &mut self.tree.baseline_self {
            column.push(baseline.own);
        }
        if let Some(column) = &mut self.tree.baseline_total {
            column.push(baseline.total);
        }
        at
    }

    fn finish(self) -> Tree {
        self.tree
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;

    use super::super::aggregate::Frame;
    use super::*;
    use crate::traces::QueryStatus;

    /// An aggregate of `stacks`: each a root-first path of `name` or
    /// `name:kind` frames and its value.
    fn aggregate(stacks: &[(&[&str], i64)]) -> Aggregate {
        let mut out = Aggregate {
            by_stack: HashMap::new(),
            stacks: HashMap::new(),
            total: 0,
            rows: stacks.len() as u64,
            timeline: None,
            status: QueryStatus::Complete,
        };
        for (path, value) in stacks {
            // Leaf first, as stored.
            let frames: Vec<Frame> = path
                .iter()
                .rev()
                .map(|frame| {
                    let (name, kind) = frame.split_once(':').unwrap_or((frame, "native"));
                    Frame {
                        name: name.into(),
                        kind: kind.into(),
                    }
                })
                .collect();
            let id = ng_flatten::stack_id(frames.iter().map(|f| (&*f.name, &*f.kind)));
            *out.by_stack.entry(id).or_default() += value;
            out.stacks.insert(id, Arc::from(frames));
            out.total += value;
        }
        out
    }

    /// Each node as `(path from the root, self, total, baseline self,
    /// baseline total)`, in output order.
    fn rows(tree: &Tree) -> Vec<(String, i64, i64, i64, i64)> {
        let mut paths: Vec<String> = Vec::new();
        (0..tree.len())
            .map(|i| {
                let name = &tree.names[tree.name[i] as usize];
                let path = match tree.parent[i] {
                    -1 => name.clone(),
                    p => format!("{}/{name}", paths[p as usize]),
                };
                paths.push(path.clone());
                (
                    path,
                    tree.self_value[i],
                    tree.total_value[i],
                    tree.baseline_self.as_ref().map_or(0, |c| c[i]),
                    tree.baseline_total.as_ref().map_or(0, |c| c[i]),
                )
            })
            .collect()
    }

    /// Every parent's total is its self plus its children's totals, on
    /// both sides, and parents come before their children.
    fn assert_consistent(tree: &Tree) {
        let n = tree.len();
        for column in [&tree.kind, &tree.name] {
            assert_eq!(column.len(), n);
            assert!(column.iter().all(|&s| (s as usize) < tree.names.len()));
        }
        let sides = [
            (Some(&tree.self_value), Some(&tree.total_value)),
            (tree.baseline_self.as_ref(), tree.baseline_total.as_ref()),
        ];
        for (own, total) in sides {
            let (Some(own), Some(total)) = (own, total) else {
                continue;
            };
            let mut sums = own.clone();
            for i in (1..n).rev() {
                let parent = tree.parent[i];
                assert!((0..i as i32).contains(&parent), "parents come first");
                sums[parent as usize] += total[i];
            }
            assert_eq!(&sums, total);
        }
        assert_eq!(tree.parent[0], -1);
    }

    #[test]
    fn an_empty_aggregate_is_the_root_alone() {
        let tree = build_tree(&aggregate(&[]), None, 100);
        assert_eq!(rows(&tree), vec![("all".to_string(), 0, 0, 0, 0)]);
        assert_eq!(tree.names, vec!["all", ""]);
        assert_eq!(tree.baseline_self, None);
        assert_eq!(tree.baseline_total, None);
    }

    #[test]
    fn stacks_merge_by_their_callers_root_first() {
        let current = aggregate(&[
            (&["main", "work", "read"], 5),
            (&["main", "work"], 2),
            (&["main", "idle"], 10),
            (&["start"], 1),
        ]);
        let tree = build_tree(&current, None, 100);
        assert_consistent(&tree);
        let row = |path: &str, own, total| (path.to_string(), own, total, 0, 0);
        assert_eq!(
            rows(&tree),
            vec![
                row("all", 0, 18),
                row("all/main", 0, 17),
                row("all/main/idle", 10, 10),
                row("all/main/work", 2, 7),
                row("all/main/work/read", 5, 5),
                row("all/start", 1, 1),
            ]
        );
    }

    #[test]
    fn the_kind_is_part_of_a_node_identity_and_orders_last() {
        let current = aggregate(&[
            (&["main", "read:kernel"], 3),
            (&["main", "read:native"], 3),
            (&["main", "open:native"], 3),
        ]);
        let tree = build_tree(&current, None, 100);
        assert_consistent(&tree);
        let kinds: Vec<(&str, &str)> = (0..tree.len())
            .map(|i| {
                (
                    tree.names[tree.name[i] as usize].as_str(),
                    tree.names[tree.kind[i] as usize].as_str(),
                )
            })
            .collect();
        assert_eq!(
            kinds,
            vec![
                ("all", ""),
                ("main", "native"),
                ("open", "native"),
                ("read", "kernel"),
                ("read", "native"),
            ]
        );
    }

    #[test]
    fn a_baseline_gives_every_node_both_sides() {
        let current = aggregate(&[(&["main", "work"], 7), (&["main", "new"], 1)]);
        let baseline = aggregate(&[(&["main", "work"], 4), (&["main", "gone"], 9)]);
        let tree = build_tree(&current, Some(&baseline), 100);
        assert_consistent(&tree);
        let row = |path: &str, s, t, bs, bt| (path.to_string(), s, t, bs, bt);
        assert_eq!(
            rows(&tree),
            vec![
                row("all", 0, 8, 0, 13),
                row("all/main", 0, 8, 0, 13),
                row("all/main/work", 7, 7, 4, 4),
                row("all/main/new", 1, 1, 0, 0),
                // Only in the baseline: zero on the current side, ordered
                // by the current total, then by name.
                row("all/main/gone", 0, 0, 9, 9),
            ]
        );
    }

    #[test]
    fn dropped_children_fold_into_other_and_totals_stay_exact() {
        // A root with one heavy chain and many light siblings.
        let light: Vec<String> = (0..50).map(|i| format!("light{i:02}")).collect();
        let mut stacks: Vec<(Vec<&str>, i64)> = vec![
            (vec!["main", "hot", "inner"], 1000),
            (vec!["main", "hot"], 500),
        ];
        for name in &light {
            stacks.push((vec!["main", name], 1));
        }
        let stacks: Vec<(&[&str], i64)> = stacks.iter().map(|(p, v)| (p.as_slice(), *v)).collect();
        let current = aggregate(&stacks);

        let full = build_tree(&current, None, 1000);
        assert_eq!(full.len(), 54);
        assert!(!full.names.iter().any(|n| n == OTHER_NODE));

        let tree = build_tree(&current, None, 6);
        assert_consistent(&tree);
        assert!(tree.len() <= 6);
        let row = |path: &str, own, total| (path.to_string(), own, total, 0, 0);
        assert_eq!(
            rows(&tree),
            vec![
                row("all", 0, 1550),
                row("all/main", 0, 1550),
                row("all/main/hot", 500, 1500),
                row("all/main/hot/inner", 1000, 1000),
                // 49 of the 50 light children; the kept one is the first
                // by name among equals. The fold node takes the sixth place.
                row("all/main/other", 49, 49),
                row("all/main/light00", 1, 1),
            ]
        );
        assert_eq!(tree.total_value[0], current.total);
    }

    #[test]
    fn a_tiny_budget_still_answers_the_root_and_its_fold() {
        let current = aggregate(&[(&["a", "b"], 3), (&["c"], 4)]);
        let tree = build_tree(&current, None, 1);
        assert_consistent(&tree);
        let row = |path: &str, own, total| (path.to_string(), own, total, 0, 0);
        assert_eq!(rows(&tree), vec![row("all", 0, 7), row("all/other", 7, 7)]);
    }

    #[test]
    fn the_budget_ranks_by_the_larger_side() {
        let current = aggregate(&[(&["small"], 1), (&["mid"], 5), (&["low"], 2)]);
        let baseline = aggregate(&[(&["small"], 100)]);
        // Room for the root, one child and the fold.
        let tree = build_tree(&current, Some(&baseline), 3);
        assert_consistent(&tree);
        let row = |path: &str, s, t, bs, bt| (path.to_string(), s, t, bs, bt);
        assert_eq!(
            rows(&tree),
            vec![
                row("all", 0, 8, 0, 100),
                row("all/other", 7, 7, 0, 0),
                row("all/small", 1, 1, 100, 100),
            ]
        );
    }

    #[test]
    fn an_unresolved_stack_keeps_its_value() {
        let mut current = aggregate(&[(&["main"], 2)]);
        current.by_stack.insert(42, 5);
        let tree = build_tree(&current, None, 100);
        assert_consistent(&tree);
        let row = |path: &str, own, total| (path.to_string(), own, total, 0, 0);
        assert_eq!(
            rows(&tree),
            vec![
                row("all", 0, 7),
                row("all/[unknown]", 5, 5),
                row("all/main", 2, 2),
            ]
        );
    }

    #[test]
    fn the_output_does_not_depend_on_map_order() {
        // Many stacks with tied values, so any order dependence shows;
        // the same aggregate rebuilt from differently ordered input (and
        // so differently seeded maps) must give the same tree.
        let names: Vec<String> = (0..200).map(|i| format!("f{i:03}")).collect();
        let paths: Vec<Vec<&str>> = (0..200)
            .map(|i| vec!["main", names[i % 20].as_str(), names[i].as_str()])
            .collect();
        let forward: Vec<(&[&str], i64)> = paths.iter().map(|p| (p.as_slice(), 1)).collect();
        let backward: Vec<(&[&str], i64)> = forward.iter().rev().copied().collect();
        for max_nodes in [1000, 60, 7] {
            let a = build_tree(&aggregate(&forward), Some(&aggregate(&backward)), max_nodes);
            let b = build_tree(&aggregate(&backward), Some(&aggregate(&forward)), max_nodes);
            assert_consistent(&a);
            assert!(a.len() <= max_nodes);
            assert_eq!(a, b);
        }
    }
}
