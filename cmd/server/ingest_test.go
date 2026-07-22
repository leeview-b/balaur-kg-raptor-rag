package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// mockProvider is a deterministic llm.Provider for handler tests.
type mockProvider struct {
	embedDim int
}

func (m *mockProvider) Name() string { return "mock" }

func (m *mockProvider) Complete(ctx context.Context, req llm.CompletionRequest) (*llm.CompletionResponse, error) {
	return &llm.CompletionResponse{
		Content:      "Mock summary of cybersecurity intelligence.",
		InputTokens:  100,
		OutputTokens: 30,
		Model:        "mock",
	}, nil
}

func (m *mockProvider) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	out := make([][]float64, len(texts))
	for i := range texts {
		vec := make([]float64, m.embedDim)
		for j := range vec {
			vec[j] = float64(i+1) * 0.01 * float64(j+1)
		}
		out[i] = vec
	}
	return out, nil
}

const sampleReport = `# APT29 Operation

## Initial Access

APT29 gained initial access through spearphishing attachments using technique T1566.001.
The adversary crafted convincing emails targeting government personnel.

## Execution

The group executed malicious payloads via T1059 command and scripting interpreter.
PowerShell scripts were used to establish a foothold on compromised hosts.

## Persistence

Persistence was achieved with T1547 boot or logon autostart execution.
`

// newTestServer builds a server backed by an in-memory DB and the mock provider,
// with a temp reports directory as the working directory's data/reports.
func newTestServer(t *testing.T) *server {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join("data", "reports"), 0o755); err != nil {
		t.Fatalf("mkdir reports: %v", err)
	}
	if err := os.MkdirAll(filepath.Join("data", "stix"), 0o755); err != nil {
		t.Fatalf("mkdir stix: %v", err)
	}

	db, err := storage.NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	router := llm.NewRouter("mock")
	router.Register(&mockProvider{embedDim: 8})

	return &server{
		router:          router,
		repo:            storage.NewRepository(db),
		defaultProvider: "mock",
		reportsDir:      "data/reports",
		stixDir:         "data/stix",
	}
}

// writeReport writes content to data/reports/<name> under the current directory.
func writeReport(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join("data", "reports", name), []byte(content), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

func doIngest(t *testing.T, srv *server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/ingest/markdown", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleIngestMarkdown(rec, req)
	return rec
}

func TestHandleIngestMarkdown_Valid(t *testing.T) {
	srv := newTestServer(t)
	writeReport(t, "apt29.md", sampleReport)

	rec := doIngest(t, srv, `{"filepath": "data/reports/apt29.md"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var result ingestBody
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if result.Filename != "apt29.md" {
		t.Errorf("filename = %q, want apt29.md", result.Filename)
	}
	if result.ChunksCreated == 0 {
		t.Error("expected at least one chunk created")
	}
	if result.Embed == nil || result.Raptor == nil {
		t.Error("expected embed and raptor sub-results")
	}
}

func TestHandleIngestMarkdown_MissingFilepath(t *testing.T) {
	srv := newTestServer(t)
	rec := doIngest(t, srv, `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleIngestMarkdown_EmptyFilepath(t *testing.T) {
	srv := newTestServer(t)
	rec := doIngest(t, srv, `{"filepath": ""}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleIngestMarkdown_PathTraversal(t *testing.T) {
	srv := newTestServer(t)
	cases := []string{
		`{"filepath": "../../etc/passwd"}`,
		`{"filepath": "data/reports/../../etc/passwd"}`,
		`{"filepath": "/etc/passwd"}`,
		`{"filepath": "outside/report.md"}`,
	}
	for _, body := range cases {
		rec := doIngest(t, srv, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, rec.Code)
		}
	}
}

func TestHandleIngestMarkdown_NotFound(t *testing.T) {
	srv := newTestServer(t)
	rec := doIngest(t, srv, `{"filepath": "data/reports/nope.md"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func doIngestSTIX(t *testing.T, srv *server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/ingest/stix", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleIngestSTIX(rec, req)
	return rec
}

// TestHandleIngestSTIX_PathTraversal is the STIX twin of the Markdown path-guard
// test: every out-of-base path must be rejected with 400 before the filesystem
// is touched, closing the arbitrary-file-read primitive (finding #1).
func TestHandleIngestSTIX_PathTraversal(t *testing.T) {
	srv := newTestServer(t)
	cases := []string{
		`{"filepath": "../../etc/passwd"}`,
		`{"filepath": "data/stix/../../etc/passwd"}`,
		`{"filepath": "/etc/passwd"}`,
		`{"filepath": "outside/bundle.json"}`,
		`{"filepath": ""}`,
	}
	for _, body := range cases {
		rec := doIngestSTIX(t, srv, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, rec.Code)
		}
	}
}

func TestHandleIngestSTIX_MissingFilepath(t *testing.T) {
	srv := newTestServer(t)
	rec := doIngestSTIX(t, srv, `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleIngestSTIX_NotFound(t *testing.T) {
	srv := newTestServer(t)
	rec := doIngestSTIX(t, srv, `{"filepath": "data/stix/nope.json"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleIngestSTIX_SingleFlight verifies STIX ingest shares the single-flight
// lock (finding #4): a request that arrives while a lock is held is rejected with
// 409 rather than racing the graph reload.
func TestHandleIngestSTIX_SingleFlight(t *testing.T) {
	srv := newTestServer(t)
	ingestMu.Lock()
	defer ingestMu.Unlock()
	rec := doIngestSTIX(t, srv, `{"filepath": "data/stix/whatever.json"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
}

// ingestBody mirrors ingest.MarkdownIngestResult for decoding the response
// without importing the ingest package's concrete type into the test.
type ingestBody struct {
	DocumentID    string          `json:"document_id"`
	Filename      string          `json:"filename"`
	ChunksCreated int             `json:"chunks_created"`
	Embed         json.RawMessage `json:"embed"`
	Raptor        json.RawMessage `json:"raptor"`
}
