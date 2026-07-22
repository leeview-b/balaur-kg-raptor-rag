package ingest

import (
	"context"
	"math"
	"math/rand"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// insertEmbeddedChunks inserts chunks carrying the given embedding vectors.
func insertEmbeddedChunks(t *testing.T, repo *storage.Repository, docID string, vecs [][]float64) {
	t.Helper()
	chunks := make([]storage.Chunk, len(vecs))
	for i, v := range vecs {
		chunks[i] = storage.Chunk{
			DocumentID:  docID,
			Content:     "level-0 chunk content describing adversary technique T1566",
			Section:     "S",
			TokenCount:  8,
			Position:    i,
			RaptorLevel: 0,
			Embedding:   storage.SerializeEmbedding(v),
			EmbedDim:    len(v),
		}
	}
	if err := repo.InsertChunks(context.Background(), chunks); err != nil {
		t.Fatalf("InsertChunks: %v", err)
	}
}

// threeGroupVecs returns 15 dim-8 vectors clustered around three basis axes.
func threeGroupVecs() [][]float64 {
	const dim = 8
	var vecs [][]float64
	for g := 0; g < 3; g++ {
		for j := 0; j < 5; j++ {
			v := make([]float64, dim)
			v[g] = 1.0
			v[(g+1)%dim] = 0.01 * float64(j) // small in-group variation
			vecs = append(vecs, v)
		}
	}
	return vecs
}

func TestBuildTree(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertEmbeddedChunks(t, repo, docID, threeGroupVecs())

	prov := &mockProvider{embedDim: 8}
	embedder := NewEmbedder(prov, repo, 10, 3)
	rb := NewRAPTORBuilder(prov, repo)

	res, summaryChunks, err := rb.BuildTree(context.Background(), docID)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	if res.ClustersCreated < 2 || res.ClustersCreated > 3 {
		t.Errorf("ClustersCreated = %d, want 2-3", res.ClustersCreated)
	}
	if res.SummariesGenerated != res.ClustersCreated {
		t.Errorf("SummariesGenerated = %d, want %d", res.SummariesGenerated, res.ClustersCreated)
	}
	if len(summaryChunks) != res.ClustersCreated {
		t.Fatalf("returned summary chunks = %d, want %d", len(summaryChunks), res.ClustersCreated)
	}

	// BuildTree returns the summaries unembedded; the caller owns the embed step.
	if _, err := embedder.EmbedChunks(context.Background(), summaryChunks); err != nil {
		t.Fatalf("EmbedChunks(summaries): %v", err)
	}

	// Level-1 summary chunks exist, one per cluster, with embeddings and the
	// mock's output-token count.
	summaries, err := repo.GetChunksByRaptorLevel(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetChunksByRaptorLevel: %v", err)
	}
	if len(summaries) != res.ClustersCreated {
		t.Fatalf("level-1 chunks = %d, want %d", len(summaries), res.ClustersCreated)
	}
	for _, s := range summaries {
		if len(s.Embedding) == 0 {
			t.Errorf("summary chunk %s has no embedding", s.ID)
		}
		if s.TokenCount != 30 {
			t.Errorf("summary chunk %s TokenCount = %d, want 30 (mock OutputTokens)", s.ID, s.TokenCount)
		}
		if s.ClusterID == "" {
			t.Errorf("summary chunk %s has no cluster id", s.ID)
		}
	}

	// Every level-0 member chunk was assigned to a cluster.
	level0, err := repo.GetChunksByRaptorLevel(context.Background(), 0)
	if err != nil {
		t.Fatalf("GetChunksByRaptorLevel: %v", err)
	}
	for _, c := range level0 {
		if c.ClusterID == "" {
			t.Errorf("level-0 chunk %s was not assigned a cluster", c.ID)
		}
	}

	// RaptorCluster records were persisted and linked to their summaries.
	clusters, err := repo.GetRaptorClustersByDocument(context.Background(), docID, 0)
	if err != nil {
		t.Fatalf("GetRaptorClustersByDocument: %v", err)
	}
	if len(clusters) != res.ClustersCreated {
		t.Errorf("persisted clusters = %d, want %d", len(clusters), res.ClustersCreated)
	}
	for _, cl := range clusters {
		if cl.SummaryChunkID == "" {
			t.Errorf("cluster %s not linked to a summary chunk", cl.ID)
		}
	}
}

func TestBuildTree_TooFewChunks(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertEmbeddedChunks(t, repo, docID, [][]float64{
		{1, 0, 0, 0},
		{0, 1, 0, 0},
	})

	prov := &mockProvider{embedDim: 4}
	rb := NewRAPTORBuilder(prov, repo)

	res, summaryChunks, err := rb.BuildTree(context.Background(), docID)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	if res.ClustersCreated != 1 {
		t.Errorf("ClustersCreated = %d, want 1", res.ClustersCreated)
	}
	if res.SummariesGenerated != 1 {
		t.Errorf("SummariesGenerated = %d, want 1", res.SummariesGenerated)
	}
	if len(summaryChunks) != 1 {
		t.Errorf("returned summary chunks = %d, want 1", len(summaryChunks))
	}
}

func TestBuildTree_NoEmbeddedChunks(t *testing.T) {
	repo := newTestRepo(t)
	docID := newDoc(t, repo)
	insertTestChunks(t, repo, docID, 5, false, 0) // chunks present, no embeddings

	prov := &mockProvider{embedDim: 8}
	rb := NewRAPTORBuilder(prov, repo)

	res, summaryChunks, err := rb.BuildTree(context.Background(), docID)
	if err != nil {
		t.Fatalf("BuildTree should not error on no embedded chunks: %v", err)
	}
	if res.ClustersCreated != 0 {
		t.Errorf("ClustersCreated = %d, want 0", res.ClustersCreated)
	}
	if len(summaryChunks) != 0 {
		t.Errorf("returned summary chunks = %d, want 0", len(summaryChunks))
	}
}

func TestKMeansClusters_TwoClusters(t *testing.T) {
	const dim = 5
	var vecs [][]float64
	for j := 0; j < 10; j++ {
		v := make([]float64, dim)
		v[0] = 1.0
		v[2] = 0.01 * float64(j)
		vecs = append(vecs, v)
	}
	for j := 0; j < 10; j++ {
		v := make([]float64, dim)
		v[1] = 1.0
		v[3] = 0.01 * float64(j)
		vecs = append(vecs, v)
	}

	rng := rand.New(rand.NewSource(1))
	assignments := kMeansClusters(vecs, 2, 50, rng)
	if len(assignments) != 20 {
		t.Fatalf("assignments length = %d, want 20", len(assignments))
	}

	groupA := assignments[0]
	groupB := assignments[10]
	if groupA == groupB {
		t.Fatalf("the two well-separated groups landed in the same cluster (%d)", groupA)
	}
	for i := 0; i < 10; i++ {
		if assignments[i] != groupA {
			t.Errorf("point %d (group A) assigned to %d, want %d", i, assignments[i], groupA)
		}
	}
	for i := 10; i < 20; i++ {
		if assignments[i] != groupB {
			t.Errorf("point %d (group B) assigned to %d, want %d", i, assignments[i], groupB)
		}
	}
}

func TestKMeansClusters_SingleCluster(t *testing.T) {
	vecs := [][]float64{{1, 0}, {0, 1}, {1, 1}}
	rng := rand.New(rand.NewSource(1))
	assignments := kMeansClusters(vecs, 1, 50, rng)
	for i, a := range assignments {
		if a != 0 {
			t.Errorf("point %d assigned to %d, want 0", i, a)
		}
	}
}

func TestKMeansClusters_MoreClustersThanPoints(t *testing.T) {
	vecs := [][]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	rng := rand.New(rand.NewSource(1))
	assignments := kMeansClusters(vecs, 5, 50, rng)
	if len(assignments) != 3 {
		t.Fatalf("assignments length = %d, want 3", len(assignments))
	}
	for i, a := range assignments {
		if a < 0 || a >= 3 {
			t.Errorf("point %d assigned to out-of-range cluster %d", i, a)
		}
	}
}

func TestNormalizeL2(t *testing.T) {
	got := normalizeL2([]float64{3, 4})
	if !almostEqual(got[0], 0.6) || !almostEqual(got[1], 0.8) {
		t.Errorf("normalizeL2([3,4]) = %v, want [0.6 0.8]", got)
	}

	zero := normalizeL2([]float64{0, 0, 0})
	for i, x := range zero {
		if math.IsNaN(x) || x != 0 {
			t.Errorf("zero vector component %d = %v, want 0", i, x)
		}
	}
}

func TestCosineSimilarity(t *testing.T) {
	if got := cosineSimilarity([]float64{1, 2, 3}, []float64{1, 2, 3}); !almostEqual(got, 1.0) {
		t.Errorf("identical vectors: got %v, want 1.0", got)
	}
	if got := cosineSimilarity([]float64{1, 0}, []float64{0, 1}); !almostEqual(got, 0.0) {
		t.Errorf("orthogonal vectors: got %v, want 0.0", got)
	}
	if got := cosineSimilarity([]float64{1, 2}, []float64{-1, -2}); !almostEqual(got, -1.0) {
		t.Errorf("opposite vectors: got %v, want -1.0", got)
	}
}

func almostEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}
