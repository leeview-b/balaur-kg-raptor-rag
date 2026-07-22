package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/graph"
)

// newGraphMux builds a mux wired to the graph handlers over a small fixed graph:
//
//	A (APT29, THREAT_ACTOR) --USES--> B (Cobalt Strike, MALWARE) --USES--> C (T1059, TECHNIQUE)
//	D (T1055, TECHNIQUE) is isolated (used for the no-path case).
func newGraphMux(t *testing.T) *http.ServeMux {
	t.Helper()
	g := graph.NewGraph()
	g.AddNode(&graph.Node{ID: "A", Name: "APT29", EntityType: "THREAT_ACTOR"})
	g.AddNode(&graph.Node{ID: "B", Name: "Cobalt Strike", EntityType: "MALWARE"})
	g.AddNode(&graph.Node{ID: "C", Name: "T1059", EntityType: "TECHNIQUE"})
	g.AddNode(&graph.Node{ID: "D", Name: "T1055", EntityType: "TECHNIQUE"})
	g.AddEdge(&graph.Edge{ID: "e1", SourceID: "A", TargetID: "B", RelType: "USES", Weight: 1})
	g.AddEdge(&graph.Edge{ID: "e2", SourceID: "B", TargetID: "C", RelType: "USES", Weight: 1})

	srv := &server{graph: g}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/graph/stats", srv.handleGraphStats)
	mux.HandleFunc("GET /api/graph/entities", srv.handleGraphEntities)
	mux.HandleFunc("GET /api/graph/search", srv.handleGraphSearch)
	mux.HandleFunc("GET /api/graph/entity/{id}", srv.handleGraphEntity)
	mux.HandleFunc("GET /api/graph/traverse", srv.handleGraphTraverse)
	mux.HandleFunc("GET /api/graph/path", srv.handleGraphPath)
	return mux
}

func graphGET(t *testing.T, mux *http.ServeMux, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestHandleGraphStats(t *testing.T) {
	mux := newGraphMux(t)
	rec := graphGET(t, mux, "/api/graph/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp graphStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.NodeCount != 4 {
		t.Errorf("node_count = %d, want 4", resp.NodeCount)
	}
	if resp.EdgeCount != 2 {
		t.Errorf("edge_count = %d, want 2", resp.EdgeCount)
	}
	if resp.EntityCounts["TECHNIQUE"] != 2 {
		t.Errorf("TECHNIQUE count = %d, want 2", resp.EntityCounts["TECHNIQUE"])
	}
}

func TestHandleGraphEntities(t *testing.T) {
	mux := newGraphMux(t)

	var all struct {
		Nodes []nodeDTO `json:"nodes"`
		Count int       `json:"count"`
	}
	rec := graphGET(t, mux, "/api/graph/entities")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if all.Count != 4 {
		t.Errorf("count = %d, want 4", all.Count)
	}

	rec = graphGET(t, mux, "/api/graph/entities?type=TECHNIQUE")
	var filtered struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if filtered.Count != 2 {
		t.Errorf("TECHNIQUE count = %d, want 2", filtered.Count)
	}
}

func TestHandleGraphSearch(t *testing.T) {
	mux := newGraphMux(t)

	rec := graphGET(t, mux, "/api/graph/search?q=APT29")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var results []struct {
		Node      nodeDTO `json:"node"`
		MatchType string  `json:"match_type"`
		Score     float64 `json:"score"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(results) != 1 || results[0].Node.ID != "A" || results[0].MatchType != "exact" {
		t.Errorf("unexpected search results: %+v", results)
	}

	// Missing q → 400.
	if rec := graphGET(t, mux, "/api/graph/search"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing q: status = %d, want 400", rec.Code)
	}
}

func TestHandleGraphEntity(t *testing.T) {
	mux := newGraphMux(t)

	rec := graphGET(t, mux, "/api/graph/entity/A")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp graphResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// A plus its one neighbor B, connected by one edge.
	if len(resp.Nodes) != 2 || len(resp.Edges) != 1 {
		t.Errorf("neighborhood = %d nodes / %d edges, want 2/1", len(resp.Nodes), len(resp.Edges))
	}

	// Unknown id → 404.
	if rec := graphGET(t, mux, "/api/graph/entity/ZZZ"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown entity: status = %d, want 404", rec.Code)
	}
}

func TestHandleGraphTraverse(t *testing.T) {
	mux := newGraphMux(t)

	rec := graphGET(t, mux, "/api/graph/traverse?start=A&depth=2&direction=both")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp graphResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Nodes) != 3 { // A, B, C
		t.Errorf("traverse reached %d nodes, want 3", len(resp.Nodes))
	}

	// Missing start → 400.
	if rec := graphGET(t, mux, "/api/graph/traverse?depth=2"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing start: status = %d, want 400", rec.Code)
	}
	// Invalid direction → 400.
	if rec := graphGET(t, mux, "/api/graph/traverse?start=A&direction=sideways"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad direction: status = %d, want 400", rec.Code)
	}
	// Unknown start node → 404.
	if rec := graphGET(t, mux, "/api/graph/traverse?start=ZZZ"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown start: status = %d, want 404", rec.Code)
	}
}

func TestHandleGraphPath(t *testing.T) {
	mux := newGraphMux(t)

	rec := graphGET(t, mux, "/api/graph/path?from=A&to=C")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp graphResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Nodes) != 3 { // A → B → C
		t.Errorf("path length = %d nodes, want 3", len(resp.Nodes))
	}

	// Missing params → 400.
	if rec := graphGET(t, mux, "/api/graph/path?from=A"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing to: status = %d, want 400", rec.Code)
	}
	// Unknown endpoint → 404.
	if rec := graphGET(t, mux, "/api/graph/path?from=A&to=ZZZ"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown endpoint: status = %d, want 404", rec.Code)
	}
	// Valid but unreachable (D is isolated) → 422.
	if rec := graphGET(t, mux, "/api/graph/path?from=A&to=D"); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unreachable path: status = %d, want 422", rec.Code)
	}
}
