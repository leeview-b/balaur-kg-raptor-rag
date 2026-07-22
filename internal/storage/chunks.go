package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

const chunkColumns = `id, document_id, content, section, token_count, embedding,
	embed_dim, position, raptor_level, cluster_id, feedback_score, created_at`

func scanChunk(s scanner) (Chunk, error) {
	var c Chunk
	var section, clusterID sql.NullString
	var embedDim sql.NullInt64
	err := s.Scan(&c.ID, &c.DocumentID, &c.Content, &section, &c.TokenCount,
		&c.Embedding, &embedDim, &c.Position, &c.RaptorLevel, &clusterID,
		&c.FeedbackScore, &c.CreatedAt)
	if err != nil {
		return Chunk{}, err
	}
	c.Section = section.String
	c.ClusterID = clusterID.String
	c.EmbedDim = int(embedDim.Int64)
	return c, nil
}

const insertChunkSQL = `INSERT INTO chunks
	(id, document_id, content, section, token_count, embedding, embed_dim,
	 position, raptor_level, cluster_id, feedback_score)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func chunkInsertArgs(c *Chunk) []any {
	return []any{
		c.ID, c.DocumentID, c.Content, nullString(c.Section), c.TokenCount,
		c.Embedding, c.EmbedDim, c.Position, c.RaptorLevel,
		nullString(c.ClusterID), c.FeedbackScore,
	}
}

// InsertChunk stores a single chunk, generating a UUID when ID is empty.
func (r *Repository) InsertChunk(ctx context.Context, chunk *Chunk) error {
	if chunk.ID == "" {
		chunk.ID = uuid.New().String()
	}
	if _, err := r.db.conn.ExecContext(ctx, insertChunkSQL, chunkInsertArgs(chunk)...); err != nil {
		return fmt.Errorf("inserting chunk %s: %w", chunk.ID, err)
	}
	return nil
}

// InsertChunks stores multiple chunks in a single transaction with a prepared
// statement.
func (r *Repository) InsertChunks(ctx context.Context, chunks []Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := r.db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, insertChunkSQL)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for i := range chunks {
		c := &chunks[i]
		if c.ID == "" {
			c.ID = uuid.New().String()
		}
		if _, err := stmt.ExecContext(ctx, chunkInsertArgs(c)...); err != nil {
			return fmt.Errorf("inserting chunk %s: %w", c.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing chunks: %w", err)
	}
	slog.Info("batch inserted chunks", "count", len(chunks))
	return nil
}

// GetChunk retrieves a chunk by ID.
func (r *Repository) GetChunk(ctx context.Context, id string) (*Chunk, error) {
	row := r.db.conn.QueryRowContext(ctx,
		`SELECT `+chunkColumns+` FROM chunks WHERE id = ?`, id)
	c, err := scanChunk(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("chunk %s not found: %w", id, err)
		}
		return nil, fmt.Errorf("getting chunk %s: %w", id, err)
	}
	return &c, nil
}

// queryChunks runs a chunk query and collects the results.
//
// The where clause is concatenated into the SQL, so callers MUST pass only
// trusted, constant SQL fragments — never caller- or user-supplied strings. All
// dynamic values must go through the args placeholders.
func (r *Repository) queryChunks(ctx context.Context, where string, args ...any) ([]Chunk, error) {
	rows, err := r.db.conn.QueryContext(ctx, `SELECT `+chunkColumns+` FROM chunks `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("querying chunks: %w", err)
	}
	defer rows.Close()

	var chunks []Chunk
	for rows.Next() {
		c, err := scanChunk(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning chunk: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// GetChunksByDocument returns all chunks for a document, ordered by position.
func (r *Repository) GetChunksByDocument(ctx context.Context, documentID string) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE document_id = ? ORDER BY position`, documentID)
}

// GetChunksByRaptorLevel returns all chunks at the given RAPTOR level.
func (r *Repository) GetChunksByRaptorLevel(ctx context.Context, level int) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE raptor_level = ? ORDER BY position`, level)
}

// GetChunksByCluster returns all chunks belonging to a RAPTOR cluster.
func (r *Repository) GetChunksByCluster(ctx context.Context, clusterID string) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE cluster_id = ? ORDER BY position`, clusterID)
}

// GetAllChunksWithEmbeddings loads all embedded chunks into memory for
// brute-force vector search.
//
// For the STIX dataset (~1,400 entities x 768 dims = ~8MB) this is fine. In
// production, use an approximate nearest neighbors index (HNSW, FAISS) instead.
func (r *Repository) GetAllChunksWithEmbeddings(ctx context.Context) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE embedding IS NOT NULL`)
}

// GetUnembeddedChunks returns all chunks where embedding IS NULL, ordered by
// created_at. This picks up BOTH Markdown chunks and Phase 3 entity-description
// chunks that still lack an embedding.
//
// Note: the ~1,792 entity chunks were batch-inserted in one transaction and
// share a second-resolution created_at, so ordering among them is arbitrary —
// which is fine, since embedding order does not matter.
func (r *Repository) GetUnembeddedChunks(ctx context.Context) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE embedding IS NULL ORDER BY created_at`)
}

// UpdateChunksCluster sets cluster_id for multiple chunks in a single
// transaction, mirroring InsertChunks' prepared-statement batching.
func (r *Repository) UpdateChunksCluster(ctx context.Context, chunkIDs []string, clusterID string) error {
	if len(chunkIDs) == 0 {
		return nil
	}
	tx, err := r.db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `UPDATE chunks SET cluster_id = ? WHERE id = ?`)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for _, id := range chunkIDs {
		if _, err := stmt.ExecContext(ctx, nullString(clusterID), id); err != nil {
			return fmt.Errorf("updating cluster for chunk %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing chunk cluster updates: %w", err)
	}
	return nil
}

// UpdateChunkEmbedding sets the embedding blob and its dimension for a chunk.
func (r *Repository) UpdateChunkEmbedding(ctx context.Context, chunkID string, embedding []byte, dim int) error {
	_, err := r.db.conn.ExecContext(ctx,
		`UPDATE chunks SET embedding = ?, embed_dim = ? WHERE id = ?`, embedding, dim, chunkID)
	if err != nil {
		return fmt.Errorf("updating embedding for chunk %s: %w", chunkID, err)
	}
	return nil
}

// UpdateChunkFeedbackScore sets a chunk's feedback score directly.
func (r *Repository) UpdateChunkFeedbackScore(ctx context.Context, chunkID string, score float64) error {
	_, err := r.db.conn.ExecContext(ctx,
		`UPDATE chunks SET feedback_score = ? WHERE id = ?`, score, chunkID)
	if err != nil {
		return fmt.Errorf("updating feedback score for chunk %s: %w", chunkID, err)
	}
	return nil
}
