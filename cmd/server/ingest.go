// ingest.go contains HTTP handlers for document ingestion endpoints.
// Follows the same error contract as graph.go (400/404/500).
//
// Note: POST /api/ingest/markdown can take several minutes on first run because
// it embeds all unembedded chunks (including ~1,792 Phase 3 entity chunks).
// The embedder logs progress every 100 chunks.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/ingest"
)

// defaultReportsDir is the base directory Markdown reports must live under. Any
// request path is constrained to this directory (see resolveReportPath).
const defaultReportsDir = "data/reports"

// ingestMu single-flights all ingestion — Markdown and STIX alike. Both paths
// mutate global DB state and swap the in-memory graph, and neither is
// concurrency-safe: Markdown embedding selects globally (WHERE embedding IS
// NULL) so overlapping runs double-embed the same chunks, and STIX derives its
// RelationshipsStored count from a before/after DB delta that miscounts under
// concurrency. Sharing one lock also stops the two from interleaving a graph
// reload. TryLock additionally blunts the trivial DoS of firing many multi-minute
// ingests at once (each returns 409 instead of piling up).
var ingestMu sync.Mutex

// ingestMarkdownRequest is the body for POST /api/ingest/markdown. Filepath is a
// pointer so a missing field (nil) is distinguishable from a present-but-empty
// string.
type ingestMarkdownRequest struct {
	Filepath *string `json:"filepath"`
}

// handleIngestMarkdown runs the full Markdown pipeline (chunk → embed → RAPTOR)
// for a report on disk.
//
// filepath is fully attacker-controlled and, unlike STIX (which requires valid
// JSON), Markdown ingest accepts any file content — so an unconstrained path is
// an arbitrary-file-read primitive that later surfaces via RAG retrieval. The
// path is therefore constrained to the reports directory before the filesystem
// is touched.
//
// The write deadline is disabled because embedding all unembedded chunks can
// take several minutes on the first run.
func (s *server) handleIngestMarkdown(w http.ResponseWriter, r *http.Request) {
	// Single-flight: reject concurrent ingests rather than double-embedding.
	if !ingestMu.TryLock() {
		writeError(w, http.StatusConflict, errors.New("an ingest is already in progress"))
		return
	}
	defer ingestMu.Unlock()

	var req ingestMarkdownRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Filepath == nil {
		writeError(w, http.StatusBadRequest, errors.New("filepath is required"))
		return
	}

	path, err := s.resolveReportPath(*req.Filepath)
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

	// DefaultProvider() returns nil if the configured default is not registered;
	// guard it so the first Embed call doesn't panic on a nil interface.
	provider := s.router.DefaultProvider()
	if provider == nil {
		writeError(w, http.StatusInternalServerError, errors.New("no llm provider available"))
		return
	}

	// The ingester is stateless, so constructing the pipeline per request is fine.
	chunker := ingest.NewMarkdownChunker(0, -1) // package defaults: 500 tokens, 2-sentence overlap
	embedder := ingest.NewEmbedder(provider, s.repo, 0, 0)
	raptor := ingest.NewRAPTORBuilder(provider, s.repo)
	ingester := ingest.NewMarkdownIngester(s.repo, chunker, embedder, raptor)

	// Disable the write deadline — embedding can take several minutes on first run.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // zero value = no deadline

	result, err := ingester.IngestFile(r.Context(), path)
	if err != nil {
		writeServerError(w, fmt.Errorf("ingesting markdown file: %w", err))
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// resolveReportPath constrains a request-supplied Markdown path to the server's
// reports directory. See resolvePathWithin for the guard semantics.
func (s *server) resolveReportPath(requested string) (string, error) {
	return resolvePathWithin(requested, s.reportsDir)
}

// resolvePathWithin validates a request-supplied path and constrains it to base.
// It rejects absolute paths and any path containing a ".." segment, then confirms
// the cleaned path still resides within base before the caller touches the
// filesystem.
//
// This is the shared arbitrary-file-read guard for every handler that opens a
// client-named file (Markdown and STIX ingest). filepath is fully
// attacker-controlled and later surfaces via graph/RAG retrieval, so an
// unconstrained path is a file-read primitive and content-disclosure channel;
// both ingest paths must route through here before the filesystem is touched.
func resolvePathWithin(requested, base string) (string, error) {
	if requested == "" {
		return "", errors.New("filepath must not be empty")
	}
	if filepath.IsAbs(requested) {
		return "", errors.New("filepath must be relative to the ingest base directory")
	}
	cleaned := filepath.Clean(requested)
	for _, seg := range strings.Split(cleaned, string(filepath.Separator)) {
		if seg == ".." {
			return "", errors.New("filepath must not contain '..' path segments")
		}
	}

	base = filepath.Clean(base)
	if cleaned != base && !strings.HasPrefix(cleaned, base+string(filepath.Separator)) {
		return "", fmt.Errorf("filepath must be within %s", base)
	}
	return cleaned, nil
}
