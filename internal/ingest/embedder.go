package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// maxEmbedWorkers caps the worker pool. SQLite serializes writers even in WAL
// mode, so more than a handful of concurrent UpdateChunkEmbedding writers just
// contend on the write lock (absorbed by busy_timeout). Three is the sweet spot.
const maxEmbedWorkers = 3

// embedStore is the narrow slice of the storage layer the Embedder needs.
// Defining it here (consumer-side) rather than depending on the concrete
// *storage.Repository keeps the Embedder decoupled from the full 30-method
// repository surface and trivially fakeable in tests.
type embedStore interface {
	GetUnembeddedChunks(ctx context.Context) ([]storage.Chunk, error)
	UpdateChunkEmbedding(ctx context.Context, chunkID string, embedding []byte, dim int) error
}

// Embedder generates embeddings for chunks using a bounded worker pool, so it
// can churn through the full corpus (Markdown chunks plus the ~1,792 Phase 3
// entity-description chunks) without overwhelming the SQLite writer or the
// Ollama backend.
type Embedder struct {
	provider   llm.Provider
	repo       embedStore
	batchSize  int // texts per Embed() call (default 10)
	numWorkers int // concurrent workers (default 3, capped at 3)
}

// NewEmbedder constructs an Embedder. Non-positive batchSize/numWorkers fall
// back to defaults (10 / 3); numWorkers is capped at maxEmbedWorkers.
func NewEmbedder(provider llm.Provider, repo embedStore, batchSize, numWorkers int) *Embedder {
	if batchSize <= 0 {
		batchSize = 10
	}
	if numWorkers <= 0 {
		numWorkers = 3
	}
	if numWorkers > maxEmbedWorkers {
		numWorkers = maxEmbedWorkers
	}
	return &Embedder{provider: provider, repo: repo, batchSize: batchSize, numWorkers: numWorkers}
}

// EmbedResult summarizes an embedding run.
type EmbedResult struct {
	ChunksProcessed int   `json:"chunks_processed"`
	ChunksFailed    int   `json:"chunks_failed"`
	Dimension       int   `json:"dimension"`
	DurationMs      int64 `json:"duration_ms"`
}

// EmbedAllUnembedded finds all chunks with nil embeddings and embeds them via
// EmbedChunks. This covers BOTH Markdown chunks and Phase 3 entity-description
// chunks.
//
// This is a POLICY convenience, not the primitive: because it selects the
// unembedded set globally (WHERE embedding IS NULL), two runs in flight at once
// would both grab the same chunks and double-embed. Callers that need this
// global sweep must serialize invocations (the ingest handler does so with a
// single-flight lock). Callers with an explicit chunk set should prefer
// EmbedChunks, which carries no such global-scan hazard.
func (e *Embedder) EmbedAllUnembedded(ctx context.Context) (*EmbedResult, error) {
	chunks, err := e.repo.GetUnembeddedChunks(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading unembedded chunks: %w", err)
	}
	return e.EmbedChunks(ctx, chunks)
}

// EmbedChunks embeds exactly the given chunks with the bounded worker pool,
// writing each vector back via UpdateChunkEmbedding. Unlike EmbedAllUnembedded
// it operates on an explicit set, so it composes safely into any flow without
// the global-scan double-embed hazard. Progress is logged every 100 chunks.
//
// It is the caller's responsibility not to hand overlapping chunk sets to two
// concurrent EmbedChunks calls for the same chunks.
func (e *Embedder) EmbedChunks(ctx context.Context, chunks []storage.Chunk) (*EmbedResult, error) {
	start := time.Now()

	total := len(chunks)
	if total == 0 {
		slog.Info("no chunks to embed; nothing to do")
		return &EmbedResult{DurationMs: time.Since(start).Milliseconds()}, nil
	}

	// Partition into batches of batchSize.
	var batches [][]storage.Chunk
	for i := 0; i < total; i += e.batchSize {
		end := i + e.batchSize
		if end > total {
			end = total
		}
		batches = append(batches, chunks[i:end])
	}

	slog.Info("starting embedding run",
		"chunks", total, "batches", len(batches),
		"batch_size", e.batchSize, "workers", e.numWorkers)

	jobs := make(chan []storage.Chunk, e.numWorkers)
	var wg sync.WaitGroup
	var (
		mu        sync.Mutex // guards dimension
		dimension int
		processed int64
		failed    int64
	)

	worker := func() {
		defer wg.Done()
		for batch := range jobs {
			texts := make([]string, len(batch))
			for i := range batch {
				texts[i] = batch[i].Content
			}

			embeddings, err := e.provider.Embed(ctx, texts)
			if err != nil {
				// Transient batch failure: log and skip, do not abort the run.
				slog.Warn("embedding batch failed", "batch_size", len(batch), "err", err)
				atomic.AddInt64(&failed, int64(len(batch)))
				continue
			}
			if len(embeddings) != len(batch) {
				slog.Error("embedding count mismatch; skipping batch",
					"want", len(batch), "got", len(embeddings))
				atomic.AddInt64(&failed, int64(len(batch)))
				continue
			}

			// Establish or validate the corpus-wide dimension. Mixing dimensions
			// corrupts vector search, so a mismatched batch is dropped.
			batchDim := len(embeddings[0])
			mu.Lock()
			if dimension == 0 {
				dimension = batchDim
			}
			agreed := dimension
			mu.Unlock()
			if batchDim != agreed {
				slog.Error("embedding dimension mismatch; skipping batch",
					"expected", agreed, "got", batchDim)
				atomic.AddInt64(&failed, int64(len(batch)))
				continue
			}

			var batchFailed int
			for i := range batch {
				vec := embeddings[i]
				if len(vec) != agreed {
					slog.Error("embedding dimension mismatch within batch",
						"expected", agreed, "got", len(vec), "chunk_id", batch[i].ID)
					batchFailed++
					continue
				}
				blob := storage.SerializeEmbedding(vec)
				if err := e.repo.UpdateChunkEmbedding(ctx, batch[i].ID, blob, agreed); err != nil {
					slog.Warn("storing embedding failed", "chunk_id", batch[i].ID, "err", err)
					batchFailed++
					continue
				}
			}
			atomic.AddInt64(&failed, int64(batchFailed))

			ok := int64(len(batch) - batchFailed)
			done := atomic.AddInt64(&processed, ok)
			if done/100 > (done-ok)/100 {
				slog.Info("embedding progress",
					"processed", done, "total", total,
					"elapsed_ms", time.Since(start).Milliseconds())
			}
		}
	}

	wg.Add(e.numWorkers)
	for i := 0; i < e.numWorkers; i++ {
		go worker()
	}
	for _, b := range batches {
		jobs <- b
	}
	close(jobs)
	wg.Wait()

	result := &EmbedResult{
		ChunksProcessed: int(processed),
		ChunksFailed:    int(failed),
		Dimension:       dimension,
		DurationMs:      time.Since(start).Milliseconds(),
	}
	slog.Info("embedding run complete",
		"processed", result.ChunksProcessed,
		"failed", result.ChunksFailed,
		"dimension", result.Dimension,
		"duration_ms", result.DurationMs)
	return result, nil
}
