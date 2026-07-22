package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"sort"
	"strings"
	"time"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// kMeansMaxIterations bounds the clustering loop; convergence usually happens
// well before this.
const kMeansMaxIterations = 50

// summaryCharBudget caps the concatenated excerpt text sent to the summarizer,
// respecting gemma3:4b's ~8K-token context window (~12,000 characters).
const summaryCharBudget = 12000

// summarySystemPrompt instructs the LLM to produce a faithful, detail-preserving
// summary of a cluster's excerpts.
const summarySystemPrompt = `You are a cybersecurity threat intelligence analyst. Summarize the following excerpts into a single, comprehensive paragraph.
Preserve all entity names, technique IDs (e.g., T1566), CVE numbers, and specific technical details.
Do not invent information not present in the excerpts.`

// raptorStore is the narrow slice of the storage layer BuildTree needs, defined
// consumer-side so the builder is decoupled from the full repository surface.
type raptorStore interface {
	GetChunksByDocument(ctx context.Context, documentID string) ([]storage.Chunk, error)
	InsertRaptorCluster(ctx context.Context, cluster *storage.RaptorCluster) error
	UpdateChunksCluster(ctx context.Context, chunkIDs []string, clusterID string) error
	InsertChunk(ctx context.Context, chunk *storage.Chunk) error
	UpdateRaptorClusterSummary(ctx context.Context, clusterID, summaryChunkID string) error
}

// RAPTORBuilder builds a two-level RAPTOR retrieval tree for a document: it
// clusters the document's embedded level-0 chunks, generates an LLM summary per
// cluster, and stores those summaries as (unembedded) level-1 chunks.
//
// BuildTree does NOT embed the summaries it creates — it returns them so the
// caller owns the embedding step. This keeps the builder's contract honest
// (cluster + summarize + persist) and free of any global-scan side effect.
//
// Known limitation: RAPTOR trees are built per-document. Phase 5's RAPTOR
// retrieval must search level-1 summaries across ALL documents, which it does at
// the retrieval layer via GetChunksByRaptorLevel(ctx, 1) globally.
//
// Known limitation: Markdown chunks are NOT linked to knowledge-graph entities,
// so KG-RAG can reach Markdown content only via vector search, not graph
// traversal. A production system would run entity extraction on Markdown chunks
// and link them via LinkChunkEntities.
type RAPTORBuilder struct {
	provider llm.Provider
	repo     raptorStore
}

// NewRAPTORBuilder constructs a RAPTORBuilder from an LLM provider (for
// summaries) and a repository. Embedding the generated summaries is the
// caller's responsibility (see BuildTree's returned chunks).
func NewRAPTORBuilder(provider llm.Provider, repo raptorStore) *RAPTORBuilder {
	return &RAPTORBuilder{provider: provider, repo: repo}
}

// RAPTORResult summarizes a BuildTree run.
type RAPTORResult struct {
	DocumentID         string `json:"document_id"`
	ClustersCreated    int    `json:"clusters_created"`
	SummariesGenerated int    `json:"summaries_generated"`
	DurationMs         int64  `json:"duration_ms"`
}

// BuildTree clusters the embedded level-0 chunks for a document and generates
// level-1 summary chunks. Two levels only: Level 0 = original, Level 1 = summary.
// RAPTOR trees are per-document. Phase 5 retrieval searches across all documents.
//
// The returned chunks are the newly created level-1 summaries. They are inserted
// WITHOUT embeddings and their clusters are already linked to them; the caller
// must embed them (via Embedder.EmbedChunks) to make them retrievable. Returning
// them — rather than embedding here — keeps BuildTree free of the embedder's
// global-scan semantics.
func (rb *RAPTORBuilder) BuildTree(ctx context.Context, documentID string) (*RAPTORResult, []storage.Chunk, error) {
	start := time.Now()
	result := &RAPTORResult{DocumentID: documentID}

	chunks, err := rb.repo.GetChunksByDocument(ctx, documentID)
	if err != nil {
		return nil, nil, fmt.Errorf("loading chunks for document %s: %w", documentID, err)
	}

	// Only the document's embedded, level-0 (original) chunks are clustered.
	var level0 []storage.Chunk
	for _, c := range chunks {
		if c.RaptorLevel == 0 && len(c.Embedding) > 0 {
			level0 = append(level0, c)
		}
	}
	if len(level0) == 0 {
		slog.Info("no embedded level-0 chunks; skipping raptor tree", "document_id", documentID)
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil, nil
	}

	k := clusterCount(len(level0))

	embeddings := make([][]float64, len(level0))
	for i := range level0 {
		embeddings[i] = storage.DeserializeEmbedding(level0[i].Embedding, level0[i].EmbedDim)
	}

	// Seed from the clock in production; tests inject a fixed seed for
	// reproducibility. Never use the package-global rand (auto-seeded in Go 1.26).
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	assignments := kMeansClusters(embeddings, k, kMeansMaxIterations, rng)

	// Group chunk indices by their assigned cluster.
	groups := make(map[int][]int)
	for i, a := range assignments {
		groups[a] = append(groups[a], i)
	}

	// summaryChunks collects the level-1 summaries created below. They are
	// returned (unembedded) so the caller owns the embedding step.
	var summaryChunks []storage.Chunk
	clusterNum := 0

	for c := 0; c < k; c++ {
		members := groups[c]
		if len(members) == 0 {
			continue
		}
		// Order members by document position for a coherent, readable summary.
		sort.Slice(members, func(i, j int) bool {
			return level0[members[i]].Position < level0[members[j]].Position
		})

		// 1. Persist the cluster.
		cluster := &storage.RaptorCluster{DocumentID: documentID, Level: 0}
		if err := rb.repo.InsertRaptorCluster(ctx, cluster); err != nil {
			return nil, nil, fmt.Errorf("inserting raptor cluster: %w", err)
		}

		// 2. Batch-assign member chunks to this cluster in one transaction.
		memberIDs := make([]string, len(members))
		texts := make([]string, len(members))
		for i, mi := range members {
			memberIDs[i] = level0[mi].ID
			texts[i] = level0[mi].Content
		}
		if err := rb.repo.UpdateChunksCluster(ctx, memberIDs, cluster.ID); err != nil {
			return nil, nil, fmt.Errorf("assigning chunks to cluster %s: %w", cluster.ID, err)
		}

		// 3-4. Summarize the cluster and store the summary as a level-1 chunk
		// with a nil embedding (the caller embeds the returned chunks).
		resp, err := rb.summarize(ctx, texts)
		if err != nil {
			return nil, nil, fmt.Errorf("summarizing cluster %d: %w", clusterNum, err)
		}
		summaryChunk := &storage.Chunk{
			DocumentID:  documentID,
			Content:     resp.Content,
			Section:     fmt.Sprintf("RAPTOR Summary - Cluster %d", clusterNum),
			TokenCount:  resp.OutputTokens, // trust the LLM's token count, not a word proxy
			Position:    clusterNum,
			RaptorLevel: 1,
			ClusterID:   cluster.ID,
		}
		if err := rb.repo.InsertChunk(ctx, summaryChunk); err != nil {
			return nil, nil, fmt.Errorf("inserting summary chunk for cluster %s: %w", cluster.ID, err)
		}

		// 5. Point the cluster at its summary chunk. Linking is independent of
		// embedding — the summary row exists — so it happens here rather than in
		// a second pass. The caller embeds the returned chunk afterwards.
		if err := rb.repo.UpdateRaptorClusterSummary(ctx, cluster.ID, summaryChunk.ID); err != nil {
			return nil, nil, fmt.Errorf("linking cluster %s to its summary: %w", cluster.ID, err)
		}

		summaryChunks = append(summaryChunks, *summaryChunk)
		clusterNum++
	}

	result.ClustersCreated = clusterNum
	result.SummariesGenerated = clusterNum
	result.DurationMs = time.Since(start).Milliseconds()
	slog.Info("raptor tree built",
		"document_id", documentID,
		"clusters", result.ClustersCreated,
		"summaries", result.SummariesGenerated,
		"duration_ms", result.DurationMs)
	return result, summaryChunks, nil
}

// clusterCount picks k for a document with n embedded chunks: k = max(2, n/5)
// capped at 10, but a single cluster when there are fewer than 3 chunks.
func clusterCount(n int) int {
	if n < 3 {
		return 1
	}
	k := n / 5
	if k < 2 {
		k = 2
	}
	if k > 10 {
		k = 10
	}
	return k
}

// summarize concatenates the cluster's excerpts (in position order, truncated to
// summaryCharBudget) and asks the LLM for a single-paragraph summary.
func (rb *RAPTORBuilder) summarize(ctx context.Context, texts []string) (*llm.CompletionResponse, error) {
	var b strings.Builder
	for _, t := range texts {
		if b.Len() > 0 && b.Len()+len(t) > summaryCharBudget {
			break
		}
		b.WriteString(t)
		b.WriteString("\n\n")
	}
	return rb.provider.Complete(ctx, llm.CompletionRequest{
		SystemPrompt: summarySystemPrompt,
		UserPrompt:   "Excerpts:\n" + b.String(),
		MaxTokens:    512,
		Temperature:  0.2,
	})
}

// kMeansClusters clusters embedding vectors into k groups using cosine
// similarity. All embeddings are L2-normalized before clustering so that
// arithmetic-mean centroids align with cosine similarity. rng is injected so
// callers control the seed: BuildTree seeds from the clock, tests pass a fixed
// seed for reproducibility (Go 1.26's global rand is auto-seeded).
//
// Returns a slice where assignments[i] is the cluster index for embeddings[i].
func kMeansClusters(embeddings [][]float64, k, maxIterations int, rng *rand.Rand) []int {
	n := len(embeddings)
	if n == 0 {
		return nil
	}
	if k < 1 {
		k = 1
	}
	if k > n {
		k = n
	}

	norm := make([][]float64, n)
	for i := range embeddings {
		norm[i] = normalizeL2(embeddings[i])
	}
	if k == 1 {
		return make([]int, n) // all in cluster 0
	}
	dim := len(norm[0])

	// Initialize centroids from k distinct random points.
	perm := rng.Perm(n)
	centroids := make([][]float64, k)
	for c := 0; c < k; c++ {
		centroids[c] = append([]float64(nil), norm[perm[c]]...)
	}

	assignments := make([]int, n)
	for i := range assignments {
		assignments[i] = -1
	}

	for iter := 0; iter < maxIterations; iter++ {
		changed := false
		for i := range norm {
			best := 0
			bestSim := math.Inf(-1)
			for c := range centroids {
				if sim := cosineSimilarity(norm[i], centroids[c]); sim > bestSim {
					bestSim = sim
					best = c
				}
			}
			if assignments[i] != best {
				assignments[i] = best
				changed = true
			}
		}

		// Recompute centroids as the mean of assigned (unit) vectors, then
		// re-normalize so cosine assignment stays valid.
		sums := make([][]float64, k)
		counts := make([]int, k)
		for c := range sums {
			sums[c] = make([]float64, dim)
		}
		for i := range norm {
			c := assignments[i]
			counts[c]++
			for d := 0; d < dim; d++ {
				sums[c][d] += norm[i][d]
			}
		}
		for c := range centroids {
			if counts[c] == 0 {
				// Empty cluster: reseed to a random point so it can attract members.
				centroids[c] = append([]float64(nil), norm[rng.Intn(n)]...)
				continue
			}
			for d := 0; d < dim; d++ {
				sums[c][d] /= float64(counts[c])
			}
			centroids[c] = normalizeL2(sums[c])
		}

		if !changed {
			break
		}
	}
	return assignments
}

// normalizeL2 returns a unit-length copy of v. A zero vector maps to a zero
// vector (no NaN).
func normalizeL2(v []float64) []float64 {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	out := make([]float64, len(v))
	norm := math.Sqrt(sum)
	if norm == 0 {
		return out
	}
	for i, x := range v {
		out[i] = x / norm
	}
	return out
}

// cosineSimilarity computes cosine similarity between two vectors. Vectors of
// zero magnitude yield 0.
func cosineSimilarity(a, b []float64) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
