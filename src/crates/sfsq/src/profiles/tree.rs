//! The call tree of one aggregate, or of two compared: stacks merged by
//! their common callers, root first, cut to a node budget; and the top
//! functions of the same stacks, taken before the cut.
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
//! - **Top functions**: a function is a `(name, kind)`, wherever it is
//!   called from. Its `self` is the value of the stacks it is the leaf
//!   of, its `total` the value of the stacks it is in — a stack counts
//!   once, however many times the function recurs in it. They are summed
//!   over every stack, so the node budget never changes them and neither
//!   [`ROOT_NODE`] nor [`OTHER_NODE`] is one. At most `max_functions` are
//!   listed: those with the largest `max(current self, baseline self)`,
//!   ordered by current self descending, then current total descending,
//!   baseline self descending, name and kind.
//!
//! Sums saturate at the `i64` range, as the aggregate's do.

use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap};

use super::aggregate::{Aggregate, UNKNOWN_FRAME};

/// A function, as the builder numbers the distinct `(name, kind)` frames
/// of both sides.
type FunctionId = u32;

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

/// The top functions of the stacks a [`Tree`] was built from, columnar:
/// one entry per function in every array. See the module docs.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TopFunctions {
    /// Per function: its name, an index into the tree's `names`.
    pub name: Vec<u32>,
    /// Per function: its frame kind, an index into the tree's `names`.
    pub kind: Vec<u32>,
    /// Per function: the value of the stacks it is the leaf of.
    pub self_value: Vec<i64>,
    /// Per function: the value of the stacks it is in.
    pub total_value: Vec<i64>,
    /// The baseline's `self_value`; `None` without a baseline.
    pub baseline_self: Option<Vec<i64>>,
    /// The baseline's `total_value`; `None` without a baseline.
    pub baseline_total: Option<Vec<i64>>,
}

impl TopFunctions {
    /// The number of functions listed.
    pub fn len(&self) -> usize {
        self.name.len()
    }

    /// Whether no function is listed.
    pub fn is_empty(&self) -> bool {
        self.name.is_empty()
    }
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

/// A node index of the full tree; the root is `0`.
type NodeId = u32;
/// No node: the root's parent, the end of a child list.
const NO_NODE: NodeId = NodeId::MAX;

/// One node of the full, uncut tree. Children are a linked list, so a
/// tree of many nodes costs no allocation per node.
struct Node {
    /// What the node calls; unused for the root.
    function: FunctionId,
    parent: NodeId,
    first_child: NodeId,
    next_sibling: NodeId,
    children: u32,
    current: Values,
    baseline: Values,
}

/// Which side of a comparison an aggregate is.
#[derive(Clone, Copy)]
enum Side {
    Current,
    Baseline,
}

impl Node {
    fn new(function: FunctionId, parent: NodeId, next_sibling: NodeId) -> Self {
        Self {
            function,
            parent,
            first_child: NO_NODE,
            next_sibling,
            children: 0,
            current: Values::default(),
            baseline: Values::default(),
        }
    }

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

/// One function's sums on both sides.
struct Function<'a> {
    name: &'a str,
    kind: &'a str,
    current: Values,
    baseline: Values,
}

impl Function<'_> {
    fn side(&mut self, side: Side) -> &mut Values {
        match side {
            Side::Current => &mut self.current,
            Side::Baseline => &mut self.baseline,
        }
    }
}

/// The full tree — nodes found by `(parent, function)` — and the
/// functions' own sums.
struct Full<'a> {
    nodes: Vec<Node>,
    functions: Vec<Function<'a>>,
}

impl<'a> Full<'a> {
    /// The `(name, kind)` of a node.
    fn label(&self, node: NodeId) -> (&'a str, &'a str) {
        if node == 0 {
            return (ROOT_NODE, "");
        }
        let function = &self.functions[self.nodes[node as usize].function as usize];
        (function.name, function.kind)
    }

    fn children(&self, node: NodeId) -> impl Iterator<Item = NodeId> + '_ {
        let first = self.nodes[node as usize].first_child;
        std::iter::successors((first != NO_NODE).then_some(first), |&child| {
            let next = self.nodes[child as usize].next_sibling;
            (next != NO_NODE).then_some(next)
        })
    }
}

/// The full tree under construction.
struct Builder<'a> {
    full: Full<'a>,
    index: hashbrown::HashMap<(NodeId, FunctionId), NodeId>,
    /// The functions by `(name, kind)`; filled from the first use of
    /// [`function`](Self::function).
    function_index: hashbrown::HashMap<(&'a str, &'a str), FunctionId>,
    /// Per function: the last stack that counted into its total, so a
    /// stack the function recurs in counts once.
    counted_in: Vec<u32>,
    /// The stacks added so far, on both sides.
    stacks: u32,
}

impl<'a> Builder<'a> {
    fn new() -> Self {
        Self {
            full: Full {
                nodes: vec![Node::new(0, NO_NODE, NO_NODE)],
                functions: Vec::new(),
            },
            index: hashbrown::HashMap::new(),
            function_index: hashbrown::HashMap::new(),
            counted_in: Vec::new(),
            stacks: 0,
        }
    }

    /// The function `(name, kind)`, new or known.
    fn function(&mut self, name: &'a str, kind: &'a str) -> FunctionId {
        let functions = &self.full.functions;
        if self.function_index.len() < functions.len() {
            // Functions were pushed without a lookup: index them now.
            self.function_index.extend(
                functions
                    .iter()
                    .enumerate()
                    .map(|(at, f)| ((f.name, f.kind), at as FunctionId)),
            );
        }
        if let Some(&function) = self.function_index.get(&(name, kind)) {
            return function;
        }
        let function = self.push_function(name, kind);
        self.function_index.insert((name, kind), function);
        function
    }

    fn push_function(&mut self, name: &'a str, kind: &'a str) -> FunctionId {
        let function = self.full.functions.len() as FunctionId;
        self.full.functions.push(Function {
            name,
            kind,
            current: Values::default(),
            baseline: Values::default(),
        });
        self.counted_in.push(0);
        function
    }

    fn child(&mut self, parent: NodeId, function: FunctionId) -> NodeId {
        let nodes = &mut self.full.nodes;
        *self.index.entry((parent, function)).or_insert_with(|| {
            let node = nodes.len() as NodeId;
            let siblings = nodes[parent as usize].first_child;
            nodes.push(Node::new(function, parent, siblings));
            nodes[parent as usize].first_child = node;
            nodes[parent as usize].children += 1;
            node
        })
    }

    /// Add every stack of `aggregate` on one side: each stack's value as
    /// the `own` of its leaf node and leaf function, and in the `total`
    /// of every function it holds. The nodes' totals come from
    /// [`finish`](Self::finish).
    fn add(&mut self, aggregate: &'a Aggregate, side: Side) {
        // The aggregate's frames as the builder's functions. The frames
        // of one aggregate are distinct, so the first side's need no
        // lookup.
        let first = self.full.functions.is_empty();
        let functions: Vec<FunctionId> = aggregate
            .frames
            .iter()
            .map(|frame| match first {
                true => self.push_function(&frame.name, &frame.kind),
                false => self.function(&frame.name, &frame.kind),
            })
            .collect();
        for (id, &value) in &aggregate.by_stack {
            self.stacks += 1;
            let mut node = 0;
            let mut leaf = None;
            let mut step = |builder: &mut Self, function: FunctionId| {
                node = builder.child(node, function);
                let counted_in = &mut builder.counted_in[function as usize];
                if *counted_in != builder.stacks {
                    *counted_in = builder.stacks;
                    let total = &mut builder.full.functions[function as usize].side(side).total;
                    *total = total.saturating_add(value);
                }
                leaf = Some(function);
            };
            match aggregate.stacks.get(id) {
                // Stored leaf first: walk from the outermost caller.
                Some(frames) => {
                    for &frame in frames.iter().rev() {
                        step(self, functions[frame as usize]);
                    }
                }
                // An aggregate resolves every id it sums; one that does
                // not still keeps its value in the tree.
                None => {
                    let unknown = self.function(UNKNOWN_FRAME, "");
                    step(self, unknown);
                }
            }
            let own = &mut self.full.nodes[node as usize].side(side).own;
            *own = own.saturating_add(value);
            if let Some(leaf) = leaf {
                let own = &mut self.full.functions[leaf as usize].side(side).own;
                *own = own.saturating_add(value);
            }
        }
    }

    /// The full tree, every node's total summed from its own value and
    /// its children's: a child's index is above its parent's, so one
    /// walk from the last node up does it.
    fn finish(self) -> Full<'a> {
        let mut full = self.full;
        for node in (0..full.nodes.len()).rev() {
            let Node {
                parent,
                current,
                baseline,
                ..
            } = &mut full.nodes[node];
            current.total = current.total.saturating_add(current.own);
            baseline.total = baseline.total.saturating_add(baseline.own);
            let (parent, current, baseline) = (*parent, current.total, baseline.total);
            if parent != NO_NODE {
                let parent = &mut full.nodes[parent as usize];
                parent.current.total = parent.current.total.saturating_add(current);
                parent.baseline.total = parent.baseline.total.saturating_add(baseline);
            }
        }
        full
    }
}

/// Build the call tree of `current`, compared with `baseline` when given,
/// of at most `max_nodes` nodes, and the at most `max_functions` top
/// functions of the same stacks (their names join the tree's string
/// table). One walk over the stacks. See the module docs for the pinned
/// semantics.
pub fn build_tree(
    current: &Aggregate,
    baseline: Option<&Aggregate>,
    max_nodes: usize,
    max_functions: usize,
) -> (Tree, TopFunctions) {
    let mut builder = Builder::new();
    builder.add(current, Side::Current);
    if let Some(baseline) = baseline {
        builder.add(baseline, Side::Baseline);
    }
    let full = builder.finish();
    let kept = keep(&full, max_nodes);
    let nodes = &full.nodes;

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
        let (name, kind) = full.label(node);
        let at = out.push(
            name,
            kind,
            parent,
            nodes[node as usize].current,
            nodes[node as usize].baseline,
        );
        let mut children: Vec<Emit> = Vec::with_capacity(nodes[node as usize].children as usize);
        let mut folded: Option<(Values, Values)> = None;
        for child in full.children(node) {
            if kept[child as usize] {
                children.push(Emit::Node(child));
            } else {
                // A fold node is a leaf: what it holds is all its own.
                let (current, baseline) = folded.get_or_insert_with(Default::default);
                let total = nodes[child as usize].current.total;
                current.add(Values { own: total, total });
                let total = nodes[child as usize].baseline.total;
                baseline.add(Values { own: total, total });
            }
        }
        children.extend(folded.map(Emit::Other));
        let key = |emit: &Emit| match *emit {
            Emit::Node(n) => {
                let (name, kind) = full.label(n);
                (Reverse(nodes[n as usize].current.total), name, kind, false)
            }
            Emit::Other((current, _)) => (Reverse(current.total), OTHER_NODE, "", true),
        };
        children.sort_unstable_by(|a, b| key(a).cmp(&key(b)));
        // Pushed in reverse, so the first child is emitted next.
        pending.extend(children.into_iter().rev().map(|child| (child, at)));
    }

    let functions = top(&full.functions, max_functions);
    let mut top = TopFunctions {
        name: Vec::with_capacity(functions.len()),
        kind: Vec::with_capacity(functions.len()),
        self_value: Vec::with_capacity(functions.len()),
        total_value: Vec::with_capacity(functions.len()),
        baseline_self: baseline.is_some().then(Vec::new),
        baseline_total: baseline.is_some().then(Vec::new),
    };
    for function in functions {
        top.name.push(out.intern(function.name));
        top.kind.push(out.intern(function.kind));
        top.self_value.push(function.current.own);
        top.total_value.push(function.current.total);
        if let Some(column) = &mut top.baseline_self {
            column.push(function.baseline.own);
        }
        if let Some(column) = &mut top.baseline_total {
            column.push(function.baseline.total);
        }
    }
    (out.finish(), top)
}

/// The `max_functions` functions to list, in output order (module docs).
fn top<'f, 'a>(functions: &'f [Function<'a>], max_functions: usize) -> Vec<&'f Function<'a>> {
    type Order<'a> = (Reverse<i64>, Reverse<i64>, Reverse<i64>, &'a str, &'a str);
    fn order<'a>(f: &Function<'a>) -> Order<'a> {
        (
            Reverse(f.current.own),
            Reverse(f.current.total),
            Reverse(f.baseline.own),
            f.name,
            f.kind,
        )
    }
    let mut functions: Vec<&Function<'a>> = functions.iter().collect();
    if functions.len() > max_functions {
        // The cut ranks by the larger side, so a function only the
        // baseline holds is not lost to it.
        let weight = |f: &Function<'_>| Reverse(f.current.own.max(f.baseline.own));
        let rank = |f: &&Function<'a>| (weight(f), order(f));
        if max_functions > 0 {
            functions.select_nth_unstable_by_key(max_functions - 1, rank);
        }
        functions.truncate(max_functions);
    }
    functions.sort_unstable_by_key(|f| order(f));
    functions
}

/// What the emission walks: a kept node, or a parent's fold node with its
/// current and baseline values.
enum Emit {
    Node(NodeId),
    Other((Values, Values)),
}

/// Which nodes the budget keeps. Nodes are taken best first from the root
/// down — a node becomes a candidate only once its parent is kept — by
/// weight, then name, kind and the order their parent was taken in, which
/// is the same for the same tree however it was built. The longest prefix
/// of that order that fits `max_nodes` together with its fold nodes is
/// kept.
fn keep(full: &Full<'_>, max_nodes: usize) -> Vec<bool> {
    let nodes = &full.nodes;
    if nodes.len() <= max_nodes {
        return vec![true; nodes.len()];
    }
    type Candidate<'a> = (
        i64,
        Reverse<&'a str>,
        Reverse<&'a str>,
        Reverse<usize>,
        NodeId,
    );
    let candidate = |node: NodeId, parent_taken: usize| -> Candidate<'_> {
        let (name, kind) = full.label(node);
        (
            nodes[node as usize].weight(),
            Reverse(name),
            Reverse(kind),
            Reverse(parent_taken),
            node,
        )
    };
    let mut heap: BinaryHeap<Candidate<'_>> = BinaryHeap::new();
    heap.push(candidate(0, 0));
    // After each take: the kept nodes with a dropped child, each of which
    // gets a fold node.
    let mut kept_children = vec![0u32; nodes.len()];
    let mut folds = 0usize;
    let mut order = Vec::new();
    let mut fitting = 0;
    while let Some((.., node)) = heap.pop() {
        let taken = order.len();
        order.push(node);
        if nodes[node as usize].children > 0 {
            folds += 1;
        }
        let parent = nodes[node as usize].parent;
        if parent != NO_NODE {
            kept_children[parent as usize] += 1;
            if kept_children[parent as usize] == nodes[parent as usize].children {
                folds -= 1;
            }
        }
        if order.len() + folds <= max_nodes {
            fitting = order.len();
        }
        if order.len() >= max_nodes {
            break;
        }
        for child in full.children(node) {
            heap.push(candidate(child, taken));
        }
    }
    // The root always stays, whatever the budget.
    let mut kept = vec![false; nodes.len()];
    for &node in &order[..fitting.max(1)] {
        kept[node as usize] = true;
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
    use super::super::aggregate::Frame;
    use super::*;

    /// An aggregate of `stacks`: each a root-first path of `name` or
    /// `name:kind` frames and its value.
    fn aggregate(stacks: &[(&[&str], i64)]) -> Aggregate {
        let mut out = Aggregate::empty(None);
        out.rows = stacks.len() as u64;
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
            let indexes = frames
                .into_iter()
                .map(|frame| {
                    let known = out.frames.iter().position(|f| *f == frame);
                    known.unwrap_or_else(|| {
                        out.frames.push(frame);
                        out.frames.len() - 1
                    }) as u32
                })
                .collect();
            out.stacks.insert(id, indexes);
            out.total += value;
        }
        out
    }

    /// The tree alone.
    fn tree_of(current: &Aggregate, baseline: Option<&Aggregate>, max_nodes: usize) -> Tree {
        build_tree(current, baseline, max_nodes, 0).0
    }

    /// The top functions as `(name:kind, self, total, baseline self,
    /// baseline total)`, in output order, checked to index the tree's
    /// string table.
    fn top_rows(
        current: &Aggregate,
        baseline: Option<&Aggregate>,
        max_nodes: usize,
        max_functions: usize,
    ) -> Vec<(String, i64, i64, i64, i64)> {
        let (tree, top) = build_tree(current, baseline, max_nodes, max_functions);
        assert_eq!(top.baseline_self.is_some(), baseline.is_some());
        assert_eq!(top.baseline_total.is_some(), baseline.is_some());
        (0..top.len())
            .map(|i| {
                (
                    format!(
                        "{}:{}",
                        tree.names[top.name[i] as usize], tree.names[top.kind[i] as usize]
                    ),
                    top.self_value[i],
                    top.total_value[i],
                    top.baseline_self.as_ref().map_or(0, |c| c[i]),
                    top.baseline_total.as_ref().map_or(0, |c| c[i]),
                )
            })
            .collect()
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
        let tree = tree_of(&aggregate(&[]), None, 100);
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
        let tree = tree_of(&current, None, 100);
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
        let tree = tree_of(&current, None, 100);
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
        let tree = tree_of(&current, Some(&baseline), 100);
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

        let full = tree_of(&current, None, 1000);
        assert_eq!(full.len(), 54);
        assert!(!full.names.iter().any(|n| n == OTHER_NODE));

        let tree = tree_of(&current, None, 6);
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
        let tree = tree_of(&current, None, 1);
        assert_consistent(&tree);
        let row = |path: &str, own, total| (path.to_string(), own, total, 0, 0);
        assert_eq!(rows(&tree), vec![row("all", 0, 7), row("all/other", 7, 7)]);
    }

    #[test]
    fn the_budget_ranks_by_the_larger_side() {
        let current = aggregate(&[(&["small"], 1), (&["mid"], 5), (&["low"], 2)]);
        let baseline = aggregate(&[(&["small"], 100)]);
        // Room for the root, one child and the fold.
        let tree = tree_of(&current, Some(&baseline), 3);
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
        let tree = tree_of(&current, None, 100);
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
    fn top_functions_sum_self_and_total_over_every_stack() {
        let current = aggregate(&[
            (&["main", "work", "read"], 5),
            (&["main", "work"], 2),
            (&["main", "idle"], 10),
            (&["start", "read"], 1),
            (&["main", "read:kernel"], 4),
        ]);
        let row = |f: &str, own, total| (f.to_string(), own, total, 0, 0);
        assert_eq!(
            top_rows(&current, None, 100, 100),
            vec![
                row("idle:native", 10, 10),
                // The leaf of two stacks, under two callers: one function.
                row("read:native", 6, 6),
                // The kind is part of the identity.
                row("read:kernel", 4, 4),
                row("work:native", 2, 7),
                // Never a leaf: ordered by total, then by name.
                row("main:native", 0, 21),
                row("start:native", 0, 1),
            ]
        );
    }

    #[test]
    fn a_recursive_function_counts_once_per_stack() {
        let current = aggregate(&[
            (&["main", "walk", "walk", "walk"], 3),
            (&["main", "walk", "leaf", "walk", "leaf"], 4),
        ]);
        let row = |f: &str, own, total| (f.to_string(), own, total, 0, 0);
        assert_eq!(
            top_rows(&current, None, 100, 100),
            vec![
                row("leaf:native", 4, 4),
                row("walk:native", 3, 7),
                row("main:native", 0, 7),
            ]
        );
        // The tree counts each node on its own path.
        let tree = tree_of(&current, None, 100);
        assert_eq!(tree.total_value[0], 7);
    }

    #[test]
    fn top_functions_are_taken_before_the_node_budget_and_cut_to_their_own() {
        let light: Vec<String> = (0..50).map(|i| format!("light{i:02}")).collect();
        let mut stacks: Vec<(Vec<&str>, i64)> = vec![(vec!["main", "hot"], 1000)];
        for name in &light {
            stacks.push((vec!["main", name, "shared"], 1));
        }
        let stacks: Vec<(&[&str], i64)> = stacks.iter().map(|(p, v)| (p.as_slice(), *v)).collect();
        let current = aggregate(&stacks);

        // The tree folds the light callers; `shared` is under each of
        // them, so no kept node names it.
        let (tree, top) = build_tree(&current, None, 4, 2);
        assert!(tree.len() <= 4);
        assert!(tree.names.iter().any(|n| n == OTHER_NODE));
        let row = |f: &str, own, total| (f.to_string(), own, total, 0, 0);
        assert_eq!(
            top_rows(&current, None, 4, 2),
            vec![row("hot:native", 1000, 1000), row("shared:native", 50, 50)]
        );
        // Names the tree did not hold joined its table.
        let named: Vec<&str> = top.name.iter().map(|&n| &*tree.names[n as usize]).collect();
        assert_eq!(named, vec!["hot", "shared"]);
        assert!(top_rows(&current, None, 4, 0).is_empty());
        // The same functions whatever the node budget.
        assert_eq!(
            top_rows(&current, None, 1000, 100),
            top_rows(&current, None, 1, 100)
        );
        assert_eq!(top_rows(&current, None, 1000, 100).len(), 53);
    }

    #[test]
    fn top_functions_carry_both_sides_and_the_cut_ranks_by_the_larger() {
        let current = aggregate(&[(&["main", "work"], 7), (&["main", "new"], 1)]);
        let baseline = aggregate(&[(&["main", "work"], 4), (&["main", "gone"], 9)]);
        let row = |f: &str, s, t, bs, bt| (f.to_string(), s, t, bs, bt);
        assert_eq!(
            top_rows(&current, Some(&baseline), 100, 100),
            vec![
                row("work:native", 7, 7, 4, 4),
                row("new:native", 1, 1, 0, 0),
                row("main:native", 0, 8, 0, 13),
                row("gone:native", 0, 0, 9, 9),
            ]
        );
        // Two places: `gone` outranks `new` by its baseline self, and
        // the output is still ordered by the current self.
        assert_eq!(
            top_rows(&current, Some(&baseline), 100, 2),
            vec![
                row("work:native", 7, 7, 4, 4),
                row("gone:native", 0, 0, 9, 9)
            ]
        );
    }

    #[test]
    fn an_unresolved_stack_is_the_unknown_function() {
        let mut current = aggregate(&[(&["main"], 2)]);
        current.by_stack.insert(42, 5);
        let row = |f: &str, own, total| (f.to_string(), own, total, 0, 0);
        assert_eq!(
            top_rows(&current, None, 100, 100),
            vec![row("[unknown]:", 5, 5), row("main:native", 2, 2)]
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
            let a = build_tree(
                &aggregate(&forward),
                Some(&aggregate(&backward)),
                max_nodes,
                9,
            );
            let b = build_tree(
                &aggregate(&backward),
                Some(&aggregate(&forward)),
                max_nodes,
                9,
            );
            assert_consistent(&a.0);
            assert!(a.0.len() <= max_nodes);
            assert_eq!(a, b);
        }
    }
}
