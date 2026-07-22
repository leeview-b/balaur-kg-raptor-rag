package graph

import (
	"errors"
	"fmt"
)

// Direction controls which edges a traversal follows.
type Direction string

const (
	DirOutgoing Direction = "outgoing" // follow only outgoing edges (source → target)
	DirIncoming Direction = "incoming" // follow only incoming edges (target → source)
	DirBoth     Direction = "both"     // follow all edges, treating them as undirected
)

// ParseDirection converts an external (e.g. query-parameter) string into a
// Direction. An empty string defaults to DirBoth; any other unrecognized value
// yields ok=false. Keeping the string↔enum mapping beside the type keeps the
// valid set in one place rather than scattered across HTTP handlers.
func ParseDirection(s string) (Direction, bool) {
	switch s {
	case "":
		return DirBoth, true
	case string(DirOutgoing):
		return DirOutgoing, true
	case string(DirIncoming):
		return DirIncoming, true
	case string(DirBoth):
		return DirBoth, true
	default:
		return "", false
	}
}

// Traversal errors, wrapped by the traversal methods so HTTP handlers can map
// them to status codes via errors.Is without matching on message text.
var (
	// ErrNodeNotFound indicates a requested start/target node is not in the graph.
	ErrNodeNotFound = errors.New("node not found")
	// ErrNoPath indicates two nodes exist but no path connects them.
	ErrNoPath = errors.New("no path between nodes")
)

// TraversalResult contains the nodes and edges discovered during a traversal.
type TraversalResult struct {
	Nodes []*Node
	Edges []*Edge
}

// BFS performs breadth-first search from a start node up to maxDepth hops. The
// direction parameter controls which edges are followed: DirOutgoing walks
// source→target edges, DirIncoming walks target→source edges, and DirBoth
// treats edges as undirected. The start node is included at depth 0. It returns
// an error wrapping ErrNodeNotFound if the start node is not in the graph.
func (g *Graph) BFS(startID string, maxDepth int, direction Direction) (*TraversalResult, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if g.nodes[startID] == nil {
		return nil, fmt.Errorf("start node %q: %w", startID, ErrNodeNotFound)
	}
	return g.bfsLocked([]string{startID}, maxDepth, direction), nil
}

// GetSubgraph returns all nodes and edges within maxDepth hops of any node in
// startIDs, expanding from every seed simultaneously and following edges in the
// given direction. Unknown start IDs are ignored; an error wrapping
// ErrNodeNotFound is returned only if none of them exist in the graph.
func (g *Graph) GetSubgraph(startIDs []string, maxDepth int, direction Direction) (*TraversalResult, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	valid := make([]string, 0, len(startIDs))
	for _, id := range startIDs {
		if g.nodes[id] != nil {
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return nil, fmt.Errorf("no valid start nodes among %v: %w", startIDs, ErrNodeNotFound)
	}
	return g.bfsLocked(valid, maxDepth, direction), nil
}

// bfsLocked runs a multi-source BFS following edges in the given direction.
// Callers must hold at least the read lock. All start IDs are seeded at depth 0;
// neighbors are expanded only from nodes whose depth is below maxDepth, so the
// result stays within the hop budget.
func (g *Graph) bfsLocked(startIDs []string, maxDepth int, dir Direction) *TraversalResult {
	result := &TraversalResult{}
	visited := make(map[string]bool)
	edgeSeen := make(map[string]bool)

	type item struct {
		id    string
		depth int
	}
	var queue []item
	for _, id := range startIDs {
		if visited[id] {
			continue
		}
		visited[id] = true
		result.Nodes = append(result.Nodes, g.nodes[id])
		queue = append(queue, item{id: id, depth: 0})
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxDepth {
			continue
		}
		for _, nb := range g.directedNeighborsLocked(cur.id, dir) {
			if !edgeSeen[nb.Edge.ID] {
				edgeSeen[nb.Edge.ID] = true
				result.Edges = append(result.Edges, nb.Edge)
			}
			if visited[nb.Node.ID] {
				continue
			}
			visited[nb.Node.ID] = true
			result.Nodes = append(result.Nodes, nb.Node)
			queue = append(queue, item{id: nb.Node.ID, depth: cur.depth + 1})
		}
	}
	return result
}

// FindPath finds a shortest path between two nodes using BFS over undirected
// edges. Path finding is intentionally undirected — a shortest connection is
// meaningful regardless of edge orientation. It returns the sequence of nodes
// and connecting edges from fromID to toID, an error wrapping ErrNodeNotFound if
// either endpoint is unknown, or ErrNoPath if toID is unreachable.
func (g *Graph) FindPath(fromID, toID string) (*TraversalResult, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if g.nodes[fromID] == nil {
		return nil, fmt.Errorf("start node %q: %w", fromID, ErrNodeNotFound)
	}
	if g.nodes[toID] == nil {
		return nil, fmt.Errorf("target node %q: %w", toID, ErrNodeNotFound)
	}
	if fromID == toID {
		return &TraversalResult{Nodes: []*Node{g.nodes[fromID]}}, nil
	}

	parent := make(map[string]string)
	parentEdge := make(map[string]*Edge)
	visited := map[string]bool{fromID: true}
	queue := []string{fromID}
	found := false

	for len(queue) > 0 && !found {
		cur := queue[0]
		queue = queue[1:]
		for _, nb := range g.neighborsLocked(cur) {
			if visited[nb.Node.ID] {
				continue
			}
			visited[nb.Node.ID] = true
			parent[nb.Node.ID] = cur
			parentEdge[nb.Node.ID] = nb.Edge
			if nb.Node.ID == toID {
				found = true
				break
			}
			queue = append(queue, nb.Node.ID)
		}
	}

	if !found {
		return nil, fmt.Errorf("from %q to %q: %w", fromID, toID, ErrNoPath)
	}

	// Walk parent pointers back from toID, then reverse into from→to order.
	var nodes []*Node
	var edges []*Edge
	for cur := toID; cur != fromID; cur = parent[cur] {
		nodes = append(nodes, g.nodes[cur])
		edges = append(edges, parentEdge[cur])
	}
	nodes = append(nodes, g.nodes[fromID])
	reverseNodes(nodes)
	reverseEdges(edges)

	return &TraversalResult{Nodes: nodes, Edges: edges}, nil
}

func reverseNodes(s []*Node) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

func reverseEdges(s []*Edge) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}
