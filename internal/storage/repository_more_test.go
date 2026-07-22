package storage

import (
	"context"
	"testing"
)

func TestNullString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want any
	}{
		{"empty maps to nil", "", nil},
		{"whitespace is preserved", " ", " "},
		{"value maps to itself", "abc", "abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nullString(tt.in); got != tt.want {
				t.Errorf("nullString(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestClampLimit(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want int
	}{
		{"zero becomes no-limit sentinel", 0, -1},
		{"negative becomes no-limit sentinel", -5, -1},
		{"one is preserved", 1, 1},
		{"positive is preserved", 50, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := clampLimit(tt.in); got != tt.want {
				t.Errorf("clampLimit(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestGetUnembeddedChunks(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	// Three embedded, two unembedded.
	embedded := make([]Chunk, 3)
	for i := range embedded {
		embedded[i] = Chunk{
			DocumentID: docID, Content: "embedded", TokenCount: 1, Position: i,
			Embedding: SerializeEmbedding([]float64{0.1, 0.2}), EmbedDim: 2,
		}
	}
	if err := r.InsertChunks(ctx, embedded); err != nil {
		t.Fatalf("InsertChunks embedded: %v", err)
	}
	unembedded := make([]Chunk, 2)
	for i := range unembedded {
		unembedded[i] = Chunk{DocumentID: docID, Content: "pending", TokenCount: 1, Position: 10 + i}
	}
	if err := r.InsertChunks(ctx, unembedded); err != nil {
		t.Fatalf("InsertChunks unembedded: %v", err)
	}

	got, err := r.GetUnembeddedChunks(ctx)
	if err != nil {
		t.Fatalf("GetUnembeddedChunks: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 unembedded chunks, got %d", len(got))
	}
	for _, c := range got {
		if len(c.Embedding) != 0 {
			t.Errorf("chunk %s should have no embedding", c.ID)
		}
	}
}

func TestUpdateChunksCluster(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	// Empty input is a no-op.
	if err := r.UpdateChunksCluster(ctx, nil, "cluster-1"); err != nil {
		t.Fatalf("UpdateChunksCluster(nil): %v", err)
	}

	chunks := make([]Chunk, 3)
	for i := range chunks {
		chunks[i] = Chunk{DocumentID: docID, Content: "member", TokenCount: 1, Position: i}
	}
	if err := r.InsertChunks(ctx, chunks); err != nil {
		t.Fatalf("InsertChunks: %v", err)
	}
	ids := []string{chunks[0].ID, chunks[1].ID, chunks[2].ID}
	if err := r.UpdateChunksCluster(ctx, ids, "cluster-1"); err != nil {
		t.Fatalf("UpdateChunksCluster: %v", err)
	}

	got, err := r.GetChunksByCluster(ctx, "cluster-1")
	if err != nil {
		t.Fatalf("GetChunksByCluster: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("expected 3 chunks in cluster, got %d", len(got))
	}
}

func TestUpdateRaptorClusterSummary(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	cluster := &RaptorCluster{DocumentID: docID, Level: 0}
	if err := r.InsertRaptorCluster(ctx, cluster); err != nil {
		t.Fatalf("InsertRaptorCluster: %v", err)
	}
	summary := &Chunk{DocumentID: docID, Content: "summary", TokenCount: 1, Position: 0, RaptorLevel: 1}
	if err := r.InsertChunk(ctx, summary); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}

	if err := r.UpdateRaptorClusterSummary(ctx, cluster.ID, summary.ID); err != nil {
		t.Fatalf("UpdateRaptorClusterSummary: %v", err)
	}

	clusters, err := r.GetRaptorClustersByDocument(ctx, docID, 0)
	if err != nil {
		t.Fatalf("GetRaptorClustersByDocument: %v", err)
	}
	if len(clusters) != 1 {
		t.Fatalf("expected 1 cluster, got %d", len(clusters))
	}
	if clusters[0].SummaryChunkID != summary.ID {
		t.Errorf("SummaryChunkID = %q, want %q", clusters[0].SummaryChunkID, summary.ID)
	}
}
