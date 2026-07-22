package ingest

import (
	"context"
	"fmt"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// mockProvider is a deterministic llm.Provider for embedder and RAPTOR tests. It
// is shared across the ingest package's tests. Keep numWorkers=1 in any test
// that inspects embedCalls, since the counter is not synchronized.
type mockProvider struct {
	embedDim   int
	failOnCall int // if > 0, fail the Nth Embed() call (1-indexed). 0 = never fail.
	embedCalls int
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
	m.embedCalls++
	if m.failOnCall > 0 && m.embedCalls == m.failOnCall {
		return nil, fmt.Errorf("simulated embedding failure on call %d", m.embedCalls)
	}
	result := make([][]float64, len(texts))
	for i := range texts {
		vec := make([]float64, m.embedDim)
		for j := range vec {
			vec[j] = float64(i+1) * 0.01 * float64(j+1)
		}
		result[i] = vec
	}
	return result, nil
}

// newDoc inserts a markdown document and returns its ID.
func newDoc(t *testing.T, repo *storage.Repository) string {
	t.Helper()
	doc := &storage.Document{Filename: "test.md", DocType: "markdown"}
	if err := repo.InsertDocument(context.Background(), doc); err != nil {
		t.Fatalf("InsertDocument: %v", err)
	}
	return doc.ID
}

// insertTestChunks inserts n chunks for a document. When embedded is true each
// chunk gets a dummy embedding of the given dimension.
func insertTestChunks(t *testing.T, repo *storage.Repository, docID string, n int, embedded bool, dim int) {
	t.Helper()
	chunks := make([]storage.Chunk, n)
	for i := range chunks {
		chunks[i] = storage.Chunk{
			DocumentID: docID,
			Content:    fmt.Sprintf("chunk content number %d", i),
			Section:    "S",
			TokenCount: 4,
			Position:   i,
		}
		if embedded {
			vec := make([]float64, dim)
			for j := range vec {
				vec[j] = 0.1
			}
			chunks[i].Embedding = storage.SerializeEmbedding(vec)
			chunks[i].EmbedDim = dim
		}
	}
	if err := repo.InsertChunks(context.Background(), chunks); err != nil {
		t.Fatalf("InsertChunks: %v", err)
	}
}

func TestEmbedAllUnembedded(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertTestChunks(t, repo, docID, 10, false, 0)

	prov := &mockProvider{embedDim: 8}
	e := NewEmbedder(prov, repo, 10, 3)
	res, err := e.EmbedAllUnembedded(context.Background())
	if err != nil {
		t.Fatalf("EmbedAllUnembedded: %v", err)
	}
	if res.ChunksProcessed != 10 {
		t.Errorf("ChunksProcessed = %d, want 10", res.ChunksProcessed)
	}
	if res.Dimension != 8 {
		t.Errorf("Dimension = %d, want 8", res.Dimension)
	}

	remaining, err := repo.GetUnembeddedChunks(context.Background())
	if err != nil {
		t.Fatalf("GetUnembeddedChunks: %v", err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected 0 unembedded chunks after run, got %d", len(remaining))
	}

	// Round-trip: every stored embedding deserializes to the mock dimension.
	all, err := repo.GetAllChunksWithEmbeddings(context.Background())
	if err != nil {
		t.Fatalf("GetAllChunksWithEmbeddings: %v", err)
	}
	if len(all) != 10 {
		t.Fatalf("expected 10 embedded chunks, got %d", len(all))
	}
	for _, c := range all {
		vec := storage.DeserializeEmbedding(c.Embedding, c.EmbedDim)
		if len(vec) != 8 {
			t.Errorf("chunk %s: deserialized dim = %d, want 8", c.ID, len(vec))
		}
	}
}

func TestEmbedAllUnembedded_SkipsAlreadyEmbedded(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertTestChunks(t, repo, docID, 5, true, 8)  // already embedded
	insertTestChunks(t, repo, docID, 5, false, 0) // need embedding

	prov := &mockProvider{embedDim: 8}
	e := NewEmbedder(prov, repo, 10, 1)
	res, err := e.EmbedAllUnembedded(context.Background())
	if err != nil {
		t.Fatalf("EmbedAllUnembedded: %v", err)
	}
	if res.ChunksProcessed != 5 {
		t.Errorf("ChunksProcessed = %d, want 5", res.ChunksProcessed)
	}
}

func TestEmbedAllUnembedded_BatchSizing(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertTestChunks(t, repo, docID, 25, false, 0)

	prov := &mockProvider{embedDim: 8}
	e := NewEmbedder(prov, repo, 10, 1) // single worker → deterministic call count
	if _, err := e.EmbedAllUnembedded(context.Background()); err != nil {
		t.Fatalf("EmbedAllUnembedded: %v", err)
	}
	if prov.embedCalls != 3 {
		t.Errorf("embedCalls = %d, want 3 (10+10+5)", prov.embedCalls)
	}
}

func TestEmbedAllUnembedded_EmptyDB(t *testing.T) {
	repo := newTestRepo(t)
	prov := &mockProvider{embedDim: 8}
	e := NewEmbedder(prov, repo, 10, 3)
	res, err := e.EmbedAllUnembedded(context.Background())
	if err != nil {
		t.Fatalf("EmbedAllUnembedded: %v", err)
	}
	if res.ChunksProcessed != 0 {
		t.Errorf("ChunksProcessed = %d, want 0", res.ChunksProcessed)
	}
}

func TestEmbedAllUnembedded_BatchFailure(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertTestChunks(t, repo, docID, 20, false, 0)

	prov := &mockProvider{embedDim: 8, failOnCall: 2}
	e := NewEmbedder(prov, repo, 10, 1) // single worker → call 2 is the 2nd batch
	res, err := e.EmbedAllUnembedded(context.Background())
	if err != nil {
		t.Fatalf("EmbedAllUnembedded should not abort on batch failure: %v", err)
	}
	if res.ChunksProcessed != 10 {
		t.Errorf("ChunksProcessed = %d, want 10", res.ChunksProcessed)
	}
	if res.ChunksFailed != 10 {
		t.Errorf("ChunksFailed = %d, want 10", res.ChunksFailed)
	}

	remaining, err := repo.GetUnembeddedChunks(context.Background())
	if err != nil {
		t.Fatalf("GetUnembeddedChunks: %v", err)
	}
	if len(remaining) != 10 {
		t.Errorf("expected 10 chunks still unembedded, got %d", len(remaining))
	}
}
