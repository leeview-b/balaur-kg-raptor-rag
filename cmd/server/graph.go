// graph.go contains HTTP handlers for knowledge-graph and STIX-ingestion
// endpoints. All handlers are methods on the server struct defined in main.go.
//
// Handler files in cmd/server/ follow a one-file-per-domain convention:
//   graph.go   — graph traversal, search, and STIX ingestion
//   (future)   query.go   — RAG query pipeline
//   (future)   feedback.go — feedback and metrics
//
// Error responses: all graph and ingest endpoints return errors as {"error": "message"}.
// Status codes: 400 = bad/missing parameters, 404 = entity/node/file not found,
// 422 = valid request but unfulfillable (e.g. unreachable path), 500 = internal.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/graph"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/ingest"
)

// nodeDTO is the D3.js-friendly JSON shape for a graph node.
type nodeDTO struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Metadata    string `json:"metadata,omitempty"`
	StixID      string `json:"stix_id,omitempty"`
}

// edgeDTO uses the "source"/"target" field names D3.js force-directed graphs
// expect, rather than the storage layer's source_id/target_id.
type edgeDTO struct {
	ID     string  `json:"id"`
	Source string  `json:"source"`
	Target string  `json:"target"`
	Type   string  `json:"type"`
	Weight float64 `json:"weight"`
}

// graphResponse is the standard payload for every graph endpoint: a set of
// nodes and the edges connecting them, ready for D3.js rendering.
type graphResponse struct {
	Nodes []nodeDTO `json:"nodes"`
	Edges []edgeDTO `json:"edges"`
}

func toNodeDTO(n *graph.Node) nodeDTO {
	return nodeDTO{
		ID:          n.ID,
		Name:        n.Name,
		Type:        n.EntityType,
		Description: n.Description,
		Metadata:    n.Metadata,
		StixID:      n.StixID,
	}
}

func toEdgeDTO(e *graph.Edge) edgeDTO {
	return edgeDTO{
		ID:     e.ID,
		Source: e.SourceID,
		Target: e.TargetID,
		Type:   e.RelType,
		Weight: e.Weight,
	}
}

// toGraphResponse converts a traversal result into the D3.js payload shape.
func toGraphResponse(res *graph.TraversalResult) graphResponse {
	out := graphResponse{
		Nodes: make([]nodeDTO, 0, len(res.Nodes)),
		Edges: make([]edgeDTO, 0, len(res.Edges)),
	}
	for _, n := range res.Nodes {
		out.Nodes = append(out.Nodes, toNodeDTO(n))
	}
	for _, e := range res.Edges {
		out.Edges = append(out.Edges, toEdgeDTO(e))
	}
	return out
}

// defaultStixDir is the base directory STIX bundles must live under. Any request
// path is constrained to this directory (see resolvePathWithin), the same guard
// applied to Markdown ingest.
const defaultStixDir = "data/stix"

// ingestSTIXRequest is the body for POST /api/ingest/stix. Filepath is a pointer
// so a missing field (nil) is distinguishable from a present-but-empty string.
type ingestSTIXRequest struct {
	Filepath *string `json:"filepath"`
}

// handleIngestSTIX ingests a STIX bundle from disk, then reloads the in-memory
// graph so subsequent queries see the new data. It distinguishes user errors
// (missing/empty/nonexistent filepath → 4xx) from internal ingestion failures
// (DB/parse errors → 500) by validating and stat-ing the path before ingesting.
//
// filepath is fully attacker-controlled, so — exactly like Markdown ingest — it
// is constrained to the STIX base directory before the filesystem is touched;
// otherwise it is an arbitrary-file-read primitive whose contents later surface
// via graph/RAG retrieval. Ingestion also shares the single-flight lock because
// it mutates global DB state and reloads the graph (see ingestMu).
func (s *server) handleIngestSTIX(w http.ResponseWriter, r *http.Request) {
	// Single-flight: reject concurrent ingests rather than racing the graph
	// reload and miscounting RelationshipsStored (a non-concurrency-safe delta).
	if !ingestMu.TryLock() {
		writeError(w, http.StatusConflict, errors.New("an ingest is already in progress"))
		return
	}
	defer ingestMu.Unlock()

	var req ingestSTIXRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Filepath == nil {
		writeError(w, http.StatusBadRequest, errors.New("filepath is required"))
		return
	}

	path, err := resolvePathWithin(*req.Filepath, s.stixDir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// A missing/unreadable file is a user error; catch it here so a genuine
	// error out of IngestFile can be treated as internal (500).
	if _, err := os.Stat(path); err != nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("file not found: %s", path))
		return
	}

	ingester := ingest.NewSTIXIngester(s.repo)
	result, err := ingester.IngestFile(r.Context(), path)
	if err != nil {
		writeServerError(w, fmt.Errorf("ingesting stix file: %w", err))
		return
	}

	if err := s.graph.LoadFromDB(r.Context(), s.repo); err != nil {
		writeServerError(w, fmt.Errorf("reloading graph after ingest: %w", err))
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// graphStatsResponse summarizes the loaded graph.
type graphStatsResponse struct {
	NodeCount    int            `json:"node_count"`
	EdgeCount    int            `json:"edge_count"`
	EntityCounts map[string]int `json:"entity_counts"`
}

// handleGraphStats returns node/edge counts and a per-type entity breakdown.
func (s *server) handleGraphStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, graphStatsResponse{
		NodeCount:    s.graph.NodeCount(),
		EdgeCount:    s.graph.EdgeCount(),
		EntityCounts: s.graph.EntityTypeCounts(),
	})
}

// handleGraphEntities lists entities from the graph, optionally filtered by
// ?type= and paginated by ?limit=&offset=.
func (s *server) handleGraphEntities(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	var nodes []*graph.Node
	if entityType := q.Get("type"); entityType != "" {
		nodes = s.graph.FindEntitiesByType(entityType)
	} else {
		nodes = s.graph.AllNodes()
	}

	limit := parseIntDefault(q.Get("limit"), 50)
	offset := parseIntDefault(q.Get("offset"), 0)
	nodes = paginateNodes(nodes, limit, offset)

	out := make([]nodeDTO, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, toNodeDTO(n))
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": out, "count": len(out)})
}

// handleGraphSearch searches entities by name via ?q=, limited by ?limit=.
func (s *server) handleGraphSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query := q.Get("q")
	if query == "" {
		writeError(w, http.StatusBadRequest, errors.New("query parameter q is required"))
		return
	}
	limit := parseIntDefault(q.Get("limit"), 10)

	type searchResultDTO struct {
		Node      nodeDTO `json:"node"`
		MatchType string  `json:"match_type"`
		Score     float64 `json:"score"`
	}
	matches := s.graph.Search(query, limit)
	out := make([]searchResultDTO, 0, len(matches))
	for _, m := range matches {
		out = append(out, searchResultDTO{
			Node:      toNodeDTO(m.Node),
			MatchType: m.MatchType,
			Score:     m.Score,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGraphEntity returns an entity plus its 1-hop neighborhood as a D3.js
// graph payload.
func (s *server) handleGraphEntity(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	node := s.graph.GetNode(id)
	if node == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("entity %q not found", id))
		return
	}

	resp := graphResponse{Nodes: []nodeDTO{toNodeDTO(node)}, Edges: nil}
	seenEdges := make(map[string]bool)
	for _, nb := range s.graph.GetNeighbors(id) {
		resp.Nodes = append(resp.Nodes, toNodeDTO(nb.Node))
		if !seenEdges[nb.Edge.ID] {
			seenEdges[nb.Edge.ID] = true
			resp.Edges = append(resp.Edges, toEdgeDTO(nb.Edge))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGraphTraverse runs a BFS from ?start= up to ?depth= hops, following
// edges in the optional ?direction=outgoing|incoming|both (default both).
func (s *server) handleGraphTraverse(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	start := q.Get("start")
	if start == "" {
		writeError(w, http.StatusBadRequest, errors.New("query parameter start is required"))
		return
	}
	direction, ok := graph.ParseDirection(q.Get("direction"))
	if !ok {
		writeError(w, http.StatusBadRequest,
			errors.New("direction must be one of outgoing, incoming, both"))
		return
	}
	depth := parseIntDefault(q.Get("depth"), 2)

	res, err := s.graph.BFS(start, depth, direction)
	if err != nil {
		writeGraphError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGraphResponse(res))
}

// handleGraphPath finds the shortest path between ?from= and ?to=.
func (s *server) handleGraphPath(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from := q.Get("from")
	to := q.Get("to")
	if from == "" || to == "" {
		writeError(w, http.StatusBadRequest, errors.New("query parameters from and to are required"))
		return
	}

	res, err := s.graph.FindPath(from, to)
	if err != nil {
		writeGraphError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toGraphResponse(res))
}

// writeGraphError maps a graph traversal error to the appropriate HTTP status:
// 404 for an unknown node, 422 for a valid-but-unreachable path, 500 otherwise.
func writeGraphError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, graph.ErrNodeNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, graph.ErrNoPath):
		writeError(w, http.StatusUnprocessableEntity, err)
	default:
		writeServerError(w, err)
	}
}

// parseIntDefault parses s as an int, returning def when s is empty or invalid.
func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// paginateNodes applies limit/offset to a node slice, tolerating out-of-range
// bounds. A non-positive limit returns everything from offset onward.
func paginateNodes(nodes []*graph.Node, limit, offset int) []*graph.Node {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(nodes) {
		return nil
	}
	nodes = nodes[offset:]
	if limit > 0 && limit < len(nodes) {
		nodes = nodes[:limit]
	}
	return nodes
}
