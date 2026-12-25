//! PP-DocLayoutV4 predicts both immediate successors and global precedence.
//! Follow PaddleX's D²RO decoder, keeping one node per distinct query.
//! https://github.com/PaddlePaddle/PaddleX/blob/develop/paddlex/inference/models/layout_analysis/utils.py
use anyhow::{ensure, Result};

const QUERIES: usize = 300;
type Edges = Vec<(usize, f32)>;

// Visit successors in query order. On each cycle discard its weakest edge
// and resume at its source. Finished subgraphs cannot acquire new cycles
// when an edge is deleted, so there is no need to restart the search.
fn remove_cycles(graph: &mut [Edges]) {
    let mut done = vec![false; graph.len()];
    let mut path = Vec::new();
    for root in 0..graph.len() {
        let mut node = root;
        while !done[node] {
            let Some(&(next, weight)) = graph[node].iter().find(|&&(to, _)| !done[to]) else {
                done[node] = true;
                let Some((parent, _, _)) = path.pop() else {
                    break;
                };
                node = parent;
                continue;
            };
            path.push((node, next, weight));
            if let Some(start) = path.iter().position(|&(from, _, _)| from == next) {
                let weakest = (start..path.len())
                    .min_by(|&a, &b| path[a].2.total_cmp(&path[b].2))
                    .expect("cycle has at least one edge");
                let (from, to, _) = path[weakest];
                graph[from].retain(|&(target, _)| target != to);
                path.truncate(weakest);
                node = from;
            } else {
                node = next;
            }
        }
    }
}

// Each connected chain of successors stays together. Place chains with
// fewer predicted predecessors first. Within a chain, break ties between
// available nodes by their precedence over the other available nodes.
fn sequence(graph: &[Edges], precedes: &[Vec<f32>]) -> Vec<usize> {
    let n = graph.len();
    let mut neighbors = vec![Vec::new(); n];
    let mut incoming = vec![0usize; n];
    for (from, edges) in graph.iter().enumerate() {
        for &(to, _) in edges {
            neighbors[from].push(to);
            neighbors[to].push(from);
            incoming[to] += 1;
        }
    }
    let mut seen = vec![false; n];
    let mut groups = Vec::new();
    for root in 0..n {
        if seen[root] {
            continue;
        }
        let mut stack = vec![root];
        seen[root] = true;
        let mut ready = Vec::new();
        let mut votes = 0.0;
        while let Some(node) = stack.pop() {
            votes += precedes.iter().map(|row| row[node]).sum::<f32>();
            if incoming[node] == 0 {
                ready.push(node);
            }
            for &other in &neighbors[node] {
                if !seen[other] {
                    seen[other] = true;
                    stack.push(other);
                }
            }
        }
        let mut ordered = Vec::new();
        while !ready.is_empty() {
            let best = ready
                .iter()
                .enumerate()
                .map(|(index, &node)| {
                    let score = ready
                        .iter()
                        .map(|&other| precedes[node][other])
                        .sum::<f32>();
                    (index, node, score)
                })
                .max_by(|a, b| a.2.total_cmp(&b.2).then(b.1.cmp(&a.1)))
                .expect("ready queue is nonempty");
            let node = ready.swap_remove(best.0);
            ordered.push(node);
            for &(to, _) in &graph[node] {
                incoming[to] -= 1;
                if incoming[to] == 0 {
                    ready.push(to);
                }
            }
        }
        groups.push((votes / ordered.len() as f32, ordered));
    }
    groups.sort_by(|a, b| a.0.total_cmp(&b.0));
    groups.into_iter().flat_map(|(_, nodes)| nodes).collect()
}

/// Return indices into the filtered detections, in reading order. Several
/// labels can share a query, in which case their original order is stable.
pub(super) fn reading_order(
    queries: &[i64],
    relative: &[f32],
    successor: &[f32],
) -> Result<Vec<usize>> {
    ensure!(
        queries.len() <= QUERIES
            && queries.iter().all(|&q| (0..QUERIES as i64).contains(&q))
            && relative.len() == QUERIES * QUERIES
            && successor.len() == QUERIES * QUERIES,
        "Invalid V4 reading order tensors"
    );
    let mut ids = queries.to_vec();
    ids.sort_unstable();
    ids.dedup();
    let mut graph = vec![Vec::new(); ids.len()];
    let mut precedes = vec![vec![0.0; ids.len()]; ids.len()];
    for (i, &from) in ids.iter().enumerate() {
        for (j, &to) in ids.iter().enumerate() {
            if i == j {
                continue;
            }
            let pair = from as usize * QUERIES + to as usize;
            let (rel, edge) = (relative[pair], successor[pair]);
            ensure!(
                rel.is_finite() && edge.is_finite(),
                "Invalid V4 ordering logit"
            );
            if edge > 0.0 {
                graph[i].push((j, edge));
            }
            let z = (-rel.abs()).exp();
            precedes[i][j] = if rel >= 0.0 { 1.0 } else { z } / (1.0 + z);
        }
    }
    remove_cycles(&mut graph);
    let order = sequence(&graph, &precedes);
    ensure!(order.len() == ids.len(), "Incomplete V4 reading order");
    let mut rank = [0; QUERIES];
    for (position, node) in order.into_iter().enumerate() {
        rank[ids[node] as usize] = position;
    }
    let mut indices: Vec<_> = (0..queries.len()).collect();
    indices.sort_by_key(|&i| rank[queries[i] as usize]);
    Ok(indices)
}

#[cfg(feature = "test-fixtures")]
pub(super) fn fixture(data: serde_json::Value) -> Result<Vec<usize>> {
    #[derive(serde::Deserialize)]
    struct Predictions {
        queries: Vec<i64>,
        relative: Vec<(usize, usize, f32)>,
        successor: Vec<(usize, usize, f32)>,
    }
    fn matrix(entries: Vec<(usize, usize, f32)>) -> Result<Vec<f32>> {
        let mut out = vec![0.0; QUERIES * QUERIES];
        for (i, j, value) in entries {
            ensure!(i < QUERIES && j < QUERIES);
            out[i * QUERIES + j] = value;
        }
        Ok(out)
    }
    let pred: Predictions = serde_json::from_value(data)?;
    reading_order(
        &pred.queries,
        &matrix(pred.relative)?,
        &matrix(pred.successor)?,
    )
}
