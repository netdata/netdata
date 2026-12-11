// SPDX-License-Identifier: GPL-3.0-or-later
//! Lower operand chains in postorder on their prepared clocks.
use super::*;

pub(super) struct BinaryParents {
    pub(super) series_root: SeriesRoot,
    pub(super) aggregate: Option<NodeId>,
    pub(super) maps: AccountedVec<(NodeId, graph::MapOperator)>,
    pub(super) root_ast: NodeId,
}

pub(super) enum Fragment<'q> {
    Ready(graph::Graph<'q>),
    InvalidModifier(crate::evaluator::MatrixModifierError),
    Binary {
        ast: NodeId,
        grid: Option<Grid>,
        parents: Option<BinaryParents>,
    },
    Subquery {
        expression: NodeId,
        window: subquery::ComputedRange,
        aggregate: Option<NodeId>,
        maps: AccountedVec<(NodeId, graph::MapOperator)>,
        root_ast: NodeId,
    },
    BareSubquery {
        ast: NodeId,
        inner: Grid,
    },
}

pub(super) fn compile_operands<'q>(
    root: Fragment<'q>,
    query: &'q CompiledQuery,
    prepared: &Prepared<'_>,
    control: &Control,
    account: &'q QueryAccounting,
) -> Result<AccountedVec<graph::Graph<'q>>, ExecutionError> {
    enum Visit<'q> {
        Operand(NodeId, Option<Grid>),
        Assemble(Fragment<'q>),
        Arguments(graph::Graph<'q>, usize),
    }
    let mut chains = AccountedVec::new(account, MemoryKind::Workspace);
    let mut pending = AccountedVec::new(account, MemoryKind::Workspace);
    let mut results = AccountedVec::new(account, MemoryKind::Workspace);
    let mut fragment = Some(root);
    loop {
        if let Some(part) = fragment.take() {
            match &part {
                Fragment::Ready(_) => pending.push(Visit::Assemble(part)),
                Fragment::InvalidModifier(_) => {
                    return Err(EvaluationError::Unsupported(
                        "streaming evaluator does not cover this binary operand",
                    )
                    .into());
                }
                Fragment::Binary { ast, grid, .. } => {
                    let Expr::Binary { left, right, .. } = query.expression.arena[*ast].expression
                    else {
                        unreachable!("typed binary")
                    };
                    let grid = *grid;
                    pending.push(Visit::Assemble(part));
                    pending.push(Visit::Operand(right, grid));
                    pending.push(Visit::Operand(left, grid));
                }
                Fragment::Subquery {
                    expression, window, ..
                } => {
                    let request = Visit::Operand(*expression, Some(window.inner));
                    pending.push(Visit::Assemble(part));
                    pending.push(request);
                }
                Fragment::BareSubquery { ast, inner } => {
                    let Expr::Subquery { expression, .. } = query.expression.arena[*ast].expression
                    else {
                        unreachable!("bare subquery")
                    };
                    let request = Visit::Operand(expression, Some(*inner));
                    pending.push(Visit::Assemble(part));
                    pending.push(request);
                }
            }
        }
        let Some(visit) = pending.pop() else { break };
        control.check()?;
        let (mut chain, next) = match visit {
            Visit::Operand(ast, grid) => {
                let ast = query
                    .expression
                    .arena
                    .unparenthesized(ast, control, account)?;
                fragment = Some(if vector_vector_binary(query, ast) {
                    Fragment::Binary {
                        ast,
                        grid,
                        parents: None,
                    }
                } else {
                    let (root, input) =
                        SeriesRoot::from_expression(query, prepared, ast, control, account)?;
                    Plan::prepare(
                        query, prepared, root, input, ast, true, grid, control, account,
                    )?
                });
                continue;
            }
            Visit::Arguments(mut chain, index) => {
                let child = results.pop().expect("completed scalar source");
                chain.bind_argument(index, child);
                (chain, index + 1)
            }
            Visit::Assemble(part) => {
                let chain = match part {
                    Fragment::Ready(chain) => chain,
                    Fragment::InvalidModifier(_) => unreachable!("checked on entry"),
                    Fragment::BareSubquery { ast, inner } => {
                        let child = results.pop().expect("subquery operand");
                        graph::Graph::bare_subquery(
                            child, &chains, inner, query, prepared, control, ast, account,
                        )?
                    }
                    Fragment::Subquery {
                        window,
                        aggregate,
                        maps,
                        root_ast,
                        ..
                    } => {
                        let child = results.pop().expect("subquery operand");
                        graph::Graph::subquery_graph(
                            child, &chains, window, aggregate, maps, query, prepared, control,
                            root_ast, account,
                        )?
                    }
                    Fragment::Binary { ast, grid, parents } => {
                        let Expr::Binary {
                            operator,
                            matching,
                            return_bool,
                            ..
                        } = &query.expression.arena[ast].expression
                        else {
                            unreachable!("typed binary")
                        };
                        let right = results.pop().expect("right operand");
                        let left = results.pop().expect("left operand");
                        let grid = grid.unwrap_or_else(|| Grid::from(prepared.evaluator_header()));
                        let matching = matching.clone().expect("typed vector matching");
                        match parents {
                            Some(parent) => graph::Graph::binary_with_parents(
                                left,
                                right,
                                &chains,
                                *operator,
                                matching,
                                *return_bool,
                                ast,
                                parent.series_root,
                                parent.aggregate,
                                parent.maps,
                                grid,
                                query,
                                prepared,
                                control,
                                parent.root_ast,
                                account,
                            )?,
                            None => graph::Graph::binary(
                                left,
                                right,
                                &chains,
                                *operator,
                                matching,
                                *return_bool,
                                grid,
                                ast,
                                prepared,
                                account,
                            ),
                        }
                    }
                };
                (chain, 0)
            }
        };
        if let Some((ast, grid)) = chain.argument_request(next) {
            pending.push(Visit::Arguments(chain, next));
            pending.push(Visit::Operand(ast, Some(grid)));
        } else {
            chain.finish_operand(&chains);
            results.push(chains.len());
            chains.push(chain);
        }
    }
    debug_assert_eq!(&results[..], &[chains.len() - 1]);
    Ok(chains)
}
