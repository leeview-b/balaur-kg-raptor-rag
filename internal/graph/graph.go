// Package graph provides a thread-safe, in-memory knowledge graph built from
// balaur's stored entities and relationships. It offers BFS traversal, shortest
// path finding, subgraph expansion, and name/type search — the read-side
// primitives that KG-RAG retrieval builds on.
package graph

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// Node represents an entity in the knowledge graph.
type Node struct {
	ID          string
	Name        string
	EntityType  string
	Description string
	Metadata    string
	StixID      string
}

// Edge represents a relationship between two nodes.
type Edge struct {
	ID       string
	SourceID string
	TargetID string
	RelType  string
	Weight   float64
}

// Neighbor represents a connected node with the edge that connects it and the
// direction of that edge relative to the queried node.
type Neighbor struct {
	Node      *Node
	Edge      *Edge
	Direction string // "outgoing" or "incoming"
}

// Graph is a thread-safe in-memory knowledge graph. Reads (traversal, search)
// take the RLock so they proceed concurrently; writes (AddNode, AddEdge,
// LoadFromDB) take the exclusive Lock.
type Graph struct {
	mu     sync.RWMutex
	nodes  map[string]*Node   // id → node
	adjOut map[string][]*Edge // source_id → outgoing edges
	adjIn  map[string][]*Edge // target_id → incoming edges
}

// NewGraph creates an empty graph.
func NewGraph() *Graph {
	return &Graph{
		nodes:  make(map[string]*Node),
		adjOut: make(map[string][]*Edge),
		adjIn:  make(map[string][]*Edge),
	}
}

// LoadFromDB replaces the graph's contents with all entities and relationships
// from the database. It loads entities and relationships with one query each
// (avoiding the N+1 pattern) and rebuilds the adjacency lists under a single
// write lock.
func (g *Graph) LoadFromDB(ctx context.Context, repo *storage.Repository) error {
	entities, err := repo.ListEntities(ctx, "", 0, 0)
	if err != nil {
		return fmt.Errorf("loading entities: %w", err)
	}
	rels, err := repo.ListAllRelationships(ctx)
	if err != nil {
		return fmt.Errorf("loading relationships: %w", err)
	}

	nodes := make(map[string]*Node, len(entities))
	adjOut := make(map[string][]*Edge)
	adjIn := make(map[string][]*Edge)

	for i := range entities {
		e := &entities[i]
		nodes[e.ID] = &Node{
			ID:          e.ID,
			Name:        e.Name,
			EntityType:  e.EntityType,
			Description: e.Description,
			Metadata:    e.Metadata,
			StixID:      e.StixID,
		}
	}
	for i := range rels {
		r := &rels[i]
		edge := &Edge{
			ID:       r.ID,
			SourceID: r.SourceID,
			TargetID: r.TargetID,
			RelType:  r.RelType,
			Weight:   r.Weight,
		}
		adjOut[edge.SourceID] = append(adjOut[edge.SourceID], edge)
		adjIn[edge.TargetID] = append(adjIn[edge.TargetID], edge)
	}

	g.mu.Lock()
	g.nodes = nodes
	g.adjOut = adjOut
	g.adjIn = adjIn
	g.mu.Unlock()

	slog.Info("knowledge graph loaded", "nodes", len(nodes), "edges", len(rels))
	return nil
}

// AddNode adds a node to the graph, overwriting any existing node with the same
// ID.
func (g *Graph) AddNode(node *Node) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nodes[node.ID] = node
}

// AddEdge adds an edge to the graph's outgoing and incoming adjacency lists.
func (g *Graph) AddEdge(edge *Edge) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.adjOut[edge.SourceID] = append(g.adjOut[edge.SourceID], edge)
	g.adjIn[edge.TargetID] = append(g.adjIn[edge.TargetID], edge)
}

// GetNode returns a node by ID, or nil if not found.
func (g *Graph) GetNode(id string) *Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.nodes[id]
}

// GetNeighbors returns all nodes directly connected to the given node, in both
// directions, along with the connecting edge and its direction.
func (g *Graph) GetNeighbors(nodeID string) []Neighbor {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.neighborsLocked(nodeID)
}

// neighborsLocked collects the neighbors of nodeID in both directions. Callers
// must already hold at least the read lock.
func (g *Graph) neighborsLocked(nodeID string) []Neighbor {
	return g.directedNeighborsLocked(nodeID, DirBoth)
}

// directedNeighborsLocked collects the neighbors of nodeID reachable by edges in
// the given direction: outgoing edges lead to their targets, incoming edges lead
// back to their sources, and DirBoth returns both. Callers must already hold at
// least the read lock; the traversal routines reuse it to avoid re-locking.
func (g *Graph) directedNeighborsLocked(nodeID string, dir Direction) []Neighbor {
	var neighbors []Neighbor
	if dir == DirOutgoing || dir == DirBoth {
		for _, e := range g.adjOut[nodeID] {
			if n := g.nodes[e.TargetID]; n != nil {
				neighbors = append(neighbors, Neighbor{Node: n, Edge: e, Direction: "outgoing"})
			}
		}
	}
	if dir == DirIncoming || dir == DirBoth {
		for _, e := range g.adjIn[nodeID] {
			if n := g.nodes[e.SourceID]; n != nil {
				neighbors = append(neighbors, Neighbor{Node: n, Edge: e, Direction: "incoming"})
			}
		}
	}
	return neighbors
}

// NodeCount returns the number of nodes in the graph.
func (g *Graph) NodeCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.nodes)
}

// EdgeCount returns the number of edges in the graph. Each edge appears once in
// the outgoing adjacency list, so summing those lengths counts every edge once.
func (g *Graph) EdgeCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	count := 0
	for _, edges := range g.adjOut {
		count += len(edges)
	}
	return count
}

// AllNodes returns every node in the graph, sorted by name.
func (g *Graph) AllNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	nodes := make([]*Node, 0, len(g.nodes))
	for _, n := range g.nodes {
		nodes = append(nodes, n)
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	return nodes
}

// EntityTypeCounts returns the number of nodes of each entity type.
func (g *Graph) EntityTypeCounts() map[string]int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	counts := make(map[string]int)
	for _, n := range g.nodes {
		counts[n.EntityType]++
	}
	return counts
}
