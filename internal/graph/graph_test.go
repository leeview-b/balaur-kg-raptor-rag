package graph

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// buildGraph constructs a graph from node IDs and directed edge pairs, wiring
// every node as a TECHNIQUE with a self-named label. It is a convenience for the
// shape-focused traversal tests.
func buildGraph(nodeIDs []string, edges [][2]string) *Graph {
	g := NewGraph()
	for _, id := range nodeIDs {
		g.AddNode(&Node{ID: id, Name: id, EntityType: "TECHNIQUE"})
	}
	for i, e := range edges {
		g.AddEdge(&Edge{
			ID:       fmt.Sprintf("edge-%d", i),
			SourceID: e[0],
			TargetID: e[1],
			RelType:  "USES",
			Weight:   1.0,
		})
	}
	return g
}

// nodeIDSet returns the set of node IDs in a traversal result.
func nodeIDSet(res *TraversalResult) map[string]bool {
	set := make(map[string]bool, len(res.Nodes))
	for _, n := range res.Nodes {
		set[n.ID] = true
	}
	return set
}

func assertNodeSet(t *testing.T, res *TraversalResult, want ...string) {
	t.Helper()
	got := nodeIDSet(res)
	if len(got) != len(res.Nodes) {
		t.Errorf("result contains duplicate nodes: %d nodes, %d unique", len(res.Nodes), len(got))
	}
	if len(got) != len(want) {
		t.Errorf("node count = %d, want %d (%v)", len(got), len(want), want)
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("missing expected node %q; got %v", id, got)
		}
	}
}

func TestGraphLoadAndNodeCount(t *testing.T) {
	ctx := context.Background()
	db, err := storage.NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	repo := storage.NewRepository(db)

	// Insert 5 entities forming a chain of 4 relationships.
	ents := make([]storage.Entity, 5)
	for i := range ents {
		ents[i] = storage.Entity{Name: fmt.Sprintf("N%d", i), EntityType: "TECHNIQUE"}
	}
	if err := repo.InsertEntities(ctx, ents); err != nil {
		t.Fatalf("InsertEntities: %v", err)
	}
	var rels []storage.Relationship
	for i := 0; i < 4; i++ {
		rels = append(rels, storage.Relationship{
			SourceID: ents[i].ID, TargetID: ents[i+1].ID, RelType: "USES",
		})
	}
	if err := repo.InsertRelationships(ctx, rels); err != nil {
		t.Fatalf("InsertRelationships: %v", err)
	}

	g := NewGraph()
	if err := g.LoadFromDB(ctx, repo); err != nil {
		t.Fatalf("LoadFromDB: %v", err)
	}
	if g.NodeCount() != 5 {
		t.Errorf("NodeCount = %d, want 5", g.NodeCount())
	}
	if g.EdgeCount() != 4 {
		t.Errorf("EdgeCount = %d, want 4", g.EdgeCount())
	}
	if node := g.GetNode(ents[0].ID); node == nil || node.Name != "N0" {
		t.Errorf("GetNode returned %+v, want N0", node)
	}
}

func TestBFS_DepthLimit(t *testing.T) {
	// Chain: A → B → C → D → E
	g := buildGraph(
		[]string{"A", "B", "C", "D", "E"},
		[][2]string{{"A", "B"}, {"B", "C"}, {"C", "D"}, {"D", "E"}},
	)

	res, err := g.BFS("A", 2, DirBoth)
	if err != nil {
		t.Fatalf("BFS depth 2: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "C")

	res, err = g.BFS("A", 4, DirBoth)
	if err != nil {
		t.Fatalf("BFS depth 4: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "C", "D", "E")
}

func TestBFS_BranchingGraph(t *testing.T) {
	// Diamond: A → B, A → C, B → D, C → D
	g := buildGraph(
		[]string{"A", "B", "C", "D"},
		[][2]string{{"A", "B"}, {"A", "C"}, {"B", "D"}, {"C", "D"}},
	)

	res, err := g.BFS("A", 1, DirBoth)
	if err != nil {
		t.Fatalf("BFS depth 1: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "C")

	res, err = g.BFS("A", 2, DirBoth)
	if err != nil {
		t.Fatalf("BFS depth 2: %v", err)
	}
	// D must be discovered exactly once despite two paths reaching it.
	assertNodeSet(t, res, "A", "B", "C", "D")
}

func TestBFS_UnknownStart(t *testing.T) {
	g := buildGraph([]string{"A"}, nil)
	_, err := g.BFS("missing", 1, DirBoth)
	if err == nil {
		t.Fatal("expected error for unknown start node, got nil")
	}
	if !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("expected ErrNodeNotFound, got %v", err)
	}
}

func TestBFS_DirectionalOutgoing(t *testing.T) {
	// A → B → C, and D → A (D points into A).
	g := buildGraph(
		[]string{"A", "B", "C", "D"},
		[][2]string{{"A", "B"}, {"B", "C"}, {"D", "A"}},
	)

	// Following only outgoing edges from A never reaches D.
	res, err := g.BFS("A", 2, DirOutgoing)
	if err != nil {
		t.Fatalf("BFS DirOutgoing: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "C")

	// Undirected traversal also reaches D via its incoming edge.
	res, err = g.BFS("A", 2, DirBoth)
	if err != nil {
		t.Fatalf("BFS DirBoth: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "C", "D")
}

func TestBFS_DirectionalIncoming(t *testing.T) {
	// Chain A → B → C.
	g := buildGraph(
		[]string{"A", "B", "C"},
		[][2]string{{"A", "B"}, {"B", "C"}},
	)

	// Walking incoming edges backward from C reaches B then A.
	res, err := g.BFS("C", 2, DirIncoming)
	if err != nil {
		t.Fatalf("BFS DirIncoming: %v", err)
	}
	assertNodeSet(t, res, "C", "B", "A")

	// C has no outgoing edges, so DirOutgoing yields only C.
	res, err = g.BFS("C", 2, DirOutgoing)
	if err != nil {
		t.Fatalf("BFS DirOutgoing: %v", err)
	}
	assertNodeSet(t, res, "C")
}

func TestFindPath(t *testing.T) {
	// Two paths to D: A → B → C → D and A → E → D (the latter is shorter).
	g := buildGraph(
		[]string{"A", "B", "C", "D", "E"},
		[][2]string{{"A", "B"}, {"B", "C"}, {"C", "D"}, {"A", "E"}, {"E", "D"}},
	)

	res, err := g.FindPath("A", "D")
	if err != nil {
		t.Fatalf("FindPath(A, D): %v", err)
	}
	// Shortest path has 3 nodes (2 hops) and 2 edges.
	if len(res.Nodes) != 3 {
		t.Errorf("path length = %d nodes, want 3 (%v)", len(res.Nodes), nodeIDSet(res))
	}
	if len(res.Edges) != 2 {
		t.Errorf("path edges = %d, want 2", len(res.Edges))
	}
	if res.Nodes[0].ID != "A" || res.Nodes[len(res.Nodes)-1].ID != "D" {
		t.Errorf("path endpoints = %s..%s, want A..D", res.Nodes[0].ID, res.Nodes[len(res.Nodes)-1].ID)
	}

	// Unknown target → ErrNodeNotFound.
	_, err = g.FindPath("A", "nonexistent")
	if !errors.Is(err, ErrNodeNotFound) {
		t.Errorf("FindPath to unknown node: expected ErrNodeNotFound, got %v", err)
	}

	// Known but unreachable target (isolated node) → ErrNoPath.
	g.AddNode(&Node{ID: "Z", Name: "Z", EntityType: "TECHNIQUE"})
	_, err = g.FindPath("A", "Z")
	if !errors.Is(err, ErrNoPath) {
		t.Errorf("FindPath to unreachable node: expected ErrNoPath, got %v", err)
	}
}

func TestGetSubgraph(t *testing.T) {
	// Two disconnected components: A → B → C and D → E → F.
	g := buildGraph(
		[]string{"A", "B", "C", "D", "E", "F"},
		[][2]string{{"A", "B"}, {"B", "C"}, {"D", "E"}, {"E", "F"}},
	)

	res, err := g.GetSubgraph([]string{"A", "D"}, 1, DirBoth)
	if err != nil {
		t.Fatalf("GetSubgraph: %v", err)
	}
	assertNodeSet(t, res, "A", "B", "D", "E")
}

func TestSearch(t *testing.T) {
	g := NewGraph()
	g.AddNode(&Node{ID: "1", Name: "APT29", EntityType: "THREAT_ACTOR"})
	g.AddNode(&Node{ID: "2", Name: "APT28", EntityType: "THREAT_ACTOR"})
	g.AddNode(&Node{ID: "3", Name: "FIN6", EntityType: "THREAT_ACTOR"})
	g.AddNode(&Node{
		ID:         "4",
		Name:       "T1566.001 - Spearphishing Attachment",
		EntityType: "TECHNIQUE",
		Metadata:   `{"attack_id":"T1566.001"}`,
	})

	exact := g.Search("APT29", 10)
	if len(exact) == 0 || exact[0].Node.Name != "APT29" || exact[0].MatchType != "exact" || exact[0].Score != 1.0 {
		t.Errorf("Search(APT29) = %+v, want exact APT29", exact)
	}

	prefix := g.Search("APT", 10)
	if len(prefix) != 2 {
		t.Fatalf("Search(APT) returned %d results, want 2", len(prefix))
	}
	for _, r := range prefix {
		if r.MatchType != "prefix" || r.Score != 0.8 {
			t.Errorf("Search(APT) result %+v, want prefix/0.8", r)
		}
	}

	contains := g.Search("spearphishing", 10)
	if len(contains) != 1 || contains[0].Node.ID != "4" || contains[0].MatchType != "contains" {
		t.Errorf("Search(spearphishing) = %+v, want 1 contains match on technique", contains)
	}

	byID := g.Search("T1566", 10)
	if len(byID) == 0 || byID[0].Node.ID != "4" {
		t.Errorf("Search(T1566) = %+v, want technique by ID", byID)
	}
}

func TestFindEntitiesByType(t *testing.T) {
	g := NewGraph()
	g.AddNode(&Node{ID: "1", Name: "APT29", EntityType: "THREAT_ACTOR"})
	g.AddNode(&Node{ID: "2", Name: "APT28", EntityType: "THREAT_ACTOR"})
	g.AddNode(&Node{ID: "3", Name: "T1059", EntityType: "TECHNIQUE"})

	actors := g.FindEntitiesByType("THREAT_ACTOR")
	if len(actors) != 2 {
		t.Errorf("THREAT_ACTOR count = %d, want 2", len(actors))
	}
	for _, n := range actors {
		if n.EntityType != "THREAT_ACTOR" {
			t.Errorf("unexpected entity type %q in THREAT_ACTOR results", n.EntityType)
		}
	}

	techniques := g.FindEntitiesByType("TECHNIQUE")
	if len(techniques) != 1 || techniques[0].ID != "3" {
		t.Errorf("TECHNIQUE results = %+v, want single T1059", techniques)
	}

	byName := g.FindEntitiesByName("apt29") // case-insensitive
	if len(byName) != 1 || byName[0].ID != "1" {
		t.Errorf("FindEntitiesByName(apt29) = %+v, want APT29", byName)
	}
}

func TestGraphThreadSafety(t *testing.T) {
	// Seed a small graph, then run concurrent readers alongside a writer. Run
	// with -race to detect data races.
	g := buildGraph(
		[]string{"A", "B", "C"},
		[][2]string{{"A", "B"}, {"B", "C"}},
	)

	var wg sync.WaitGroup
	const readers = 10
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				g.BFS("A", 2, DirBoth)
				g.Search("A", 5)
				g.GetNeighbors("A")
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 100; j++ {
			g.AddNode(&Node{ID: fmt.Sprintf("X%d", j), Name: "X", EntityType: "MALWARE"})
		}
	}()

	wg.Wait()
}
