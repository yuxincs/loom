package main

import (
	"cmp"
	"errors"
	"math"
	"slices"
)

type ocrRegion struct {
	Kind string `json:"kind"`
	BBox [4]int `json:"bbox"`
}

func boxArea(b [4]int) float32 {
	return float32(max(0, b[2]-b[0]) * max(0, b[3]-b[1]))
}

func boxIntersection(a, b [4]int) float32 {
	return boxArea([4]int{max(a[0], b[0]), max(a[1], b[1]), min(a[2], b[2]), min(a[3], b[3])})
}

// A paragraph and its individual lines can have low IoU even when one
// encloses the other. Keep larger text blocks and distinct embedded visuals.
func filterOverlaps(regions []ocrRegion, w, h int) []ocrRegion {
	maxArea := float32(w*h) * 0.93
	if w > h {
		maxArea = float32(w*h) * 0.82
	}
	oversized := func(r ocrRegion) bool { return r.Kind == "figure" && boxArea(r.BBox) > maxArea }
	if slices.ContainsFunc(regions, func(r ocrRegion) bool { return r.Kind != "ignore" && !oversized(r) }) {
		regions = slices.DeleteFunc(regions, oversized)
	}
	visual := func(k string) bool { return k == "figure" || k == "seal" || k == "chart" }
	remove := make([]bool, len(regions))
	for i, a := range regions {
		if a.Kind == "ignore" {
			continue
		}
		for j := i + 1; j < len(regions) && !remove[i]; j++ {
			b := regions[j]
			if remove[j] || b.Kind == "ignore" {
				continue
			}
			first, second := boxArea(a.BBox), boxArea(b.BBox)
			overlap := boxIntersection(a.BBox, b.BBox) / min(first, second)
			if overlap > 0.5 && (a.Kind == "inline_formula" || b.Kind == "inline_formula") {
				remove[i], remove[j] = a.Kind == "inline_formula", b.Kind == "inline_formula"
			} else if overlap > 0.7 && (a.Kind == b.Kind || !visual(a.Kind) && !visual(b.Kind)) {
				if first >= second {
					remove[j] = true
				} else {
					remove[i] = true
				}
			}
		}
	}
	keep := regions[:0]
	for i, r := range regions {
		if !remove[i] {
			keep = append(keep, r)
		}
	}
	return keep
}

// PP-DocLayoutV4 predicts both immediate successors and global precedence.
// Follow PaddleX's D²RO decoder with one node per distinct query.
const layoutQueries = 300

type orderEdge struct {
	from, to int
	weight   float32
}

func finiteLogit(v float32) bool {
	return v >= -math.MaxFloat32 && v <= math.MaxFloat32
}

func readingOrder(queries []int64, relative, successor []float32) ([]int, error) {
	const matrix = layoutQueries * layoutQueries
	if len(queries) > layoutQueries || len(relative) != matrix || len(successor) != matrix {
		return nil, errors.New("invalid layout order dimensions")
	}
	ids := slices.Clone(queries)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > 0 && (ids[0] < 0 || ids[len(ids)-1] >= layoutQueries) {
		return nil, errors.New("invalid layout query")
	}
	graph := make([][]orderEdge, len(ids))
	precedes := make([][]float32, len(ids))
	for i, from := range ids {
		precedes[i] = make([]float32, len(ids))
		for j, to := range ids {
			if i == j {
				continue
			}
			k := from*layoutQueries + to
			rel, edge := relative[k], successor[k]
			if !finiteLogit(rel) || !finiteLogit(edge) {
				return nil, errors.New("invalid layout order score")
			}
			if edge > 0 {
				graph[i] = append(graph[i], orderEdge{i, j, edge})
			}
			z := float32(math.Exp(-math.Abs(float64(rel))))
			if rel >= 0 {
				precedes[i][j] = 1 / (1 + z)
			} else {
				precedes[i][j] = z / (1 + z)
			}
		}
	}
	removeOrderCycles(graph)
	order := orderSequence(graph, precedes)
	if len(order) != len(ids) {
		return nil, errors.New("incomplete layout order")
	}
	var rank [layoutQueries]int
	for i, node := range order {
		rank[ids[node]] = i
	}
	// Multiple labels on the same query retain their relative order.
	indices := make([]int, len(queries))
	for i := range indices {
		indices[i] = i
	}
	slices.SortStableFunc(indices, func(i, j int) int { return cmp.Compare(rank[queries[i]], rank[queries[j]]) })
	return indices, nil
}

// Remove the weakest edge of each cycle and resume at its source. A
// finished subgraph cannot acquire new cycles from removing an edge.
func removeOrderCycles(graph [][]orderEdge) {
	done := make([]bool, len(graph))
	var path []orderEdge
	for root := range graph {
		for node := root; !done[node]; {
			i := slices.IndexFunc(graph[node], func(e orderEdge) bool { return !done[e.to] })
			if i < 0 {
				done[node] = true
				if len(path) == 0 {
					break
				}
				node = path[len(path)-1].from
				path = path[:len(path)-1]
				continue
			}
			next := graph[node][i]
			path = append(path, next)
			start := slices.IndexFunc(path, func(e orderEdge) bool { return e.from == next.to })
			if start < 0 {
				node = next.to
				continue
			}
			weakest := start
			for j := start + 1; j < len(path); j++ {
				if path[j].weight < path[weakest].weight {
					weakest = j
				}
			}
			edge := path[weakest]
			node = edge.from
			graph[node] = slices.DeleteFunc(graph[node], func(e orderEdge) bool { return e.to == edge.to })
			path = path[:weakest]
		}
	}
}

// Keep connected chains together. Within each chain take the most likely
// next node among those with no remaining predecessors, then order chains
// by their average number of predicted predecessors.
func orderSequence(graph [][]orderEdge, precedes [][]float32) []int {
	n := len(graph)
	neighbors := make([][]int, n)
	incoming := make([]int, n)
	for from, edges := range graph {
		for _, edge := range edges {
			neighbors[from] = append(neighbors[from], edge.to)
			neighbors[edge.to] = append(neighbors[edge.to], from)
			incoming[edge.to]++
		}
	}
	type group struct {
		votes float32
		nodes []int
	}
	var groups []group
	seen := make([]bool, n)
	for root := range graph {
		if seen[root] {
			continue
		}
		seen[root] = true
		stack := []int{root}
		var ready []int
		var chain group
		for len(stack) > 0 {
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			var votes float32
			for _, row := range precedes {
				votes += row[node]
			}
			chain.votes += votes
			if incoming[node] == 0 {
				ready = append(ready, node)
			}
			for _, other := range neighbors[node] {
				if !seen[other] {
					seen[other] = true
					stack = append(stack, other)
				}
			}
		}
		for len(ready) > 0 {
			best, highest := 0, float32(-1)
			for i, node := range ready {
				var score float32
				for _, other := range ready {
					score += precedes[node][other]
				}
				if score > highest || score == highest && node < ready[best] {
					best, highest = i, score
				}
			}
			node := ready[best]
			ready[best] = ready[len(ready)-1]
			ready = ready[:len(ready)-1]
			chain.nodes = append(chain.nodes, node)
			for _, e := range graph[node] {
				incoming[e.to]--
				if incoming[e.to] == 0 {
					ready = append(ready, e.to)
				}
			}
		}
		chain.votes /= float32(len(chain.nodes))
		groups = append(groups, chain)
	}
	slices.SortStableFunc(groups, func(a, b group) int { return cmp.Compare(a.votes, b.votes) })
	order := make([]int, 0, n)
	for _, g := range groups {
		order = append(order, g.nodes...)
	}
	return order
}
