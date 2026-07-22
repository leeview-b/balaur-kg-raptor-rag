package storage

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

func scanFeedback(s scanner) (Feedback, error) {
	var fb Feedback
	var chunkID, comment sql.NullString
	if err := s.Scan(&fb.ID, &fb.QueryID, &chunkID, &fb.Rating, &comment, &fb.CreatedAt); err != nil {
		return Feedback{}, err
	}
	fb.ChunkID = chunkID.String
	fb.Comment = comment.String
	return fb, nil
}

// InsertFeedback stores a rating, generating a UUID when ID is empty.
func (r *Repository) InsertFeedback(ctx context.Context, fb *Feedback) error {
	if fb.ID == "" {
		fb.ID = uuid.New().String()
	}
	_, err := r.db.conn.ExecContext(ctx,
		`INSERT INTO feedback (id, query_id, chunk_id, rating, comment) VALUES (?, ?, ?, ?, ?)`,
		fb.ID, fb.QueryID, nullString(fb.ChunkID), fb.Rating, nullString(fb.Comment))
	if err != nil {
		return fmt.Errorf("inserting feedback %s: %w", fb.ID, err)
	}
	return nil
}

func (r *Repository) queryFeedback(ctx context.Context, where string, args ...any) ([]Feedback, error) {
	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT id, query_id, chunk_id, rating, comment, created_at FROM feedback `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("querying feedback: %w", err)
	}
	defer rows.Close()

	var items []Feedback
	for rows.Next() {
		fb, err := scanFeedback(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning feedback: %w", err)
		}
		items = append(items, fb)
	}
	return items, rows.Err()
}

// GetFeedbackByQuery returns all feedback tied to a query.
func (r *Repository) GetFeedbackByQuery(ctx context.Context, queryID string) ([]Feedback, error) {
	return r.queryFeedback(ctx, `WHERE query_id = ? ORDER BY created_at`, queryID)
}

// GetFeedbackByChunk returns all feedback tied to a chunk.
func (r *Repository) GetFeedbackByChunk(ctx context.Context, chunkID string) ([]Feedback, error) {
	return r.queryFeedback(ctx, `WHERE chunk_id = ? ORDER BY created_at`, chunkID)
}

// GetChunkFeedbackScore returns the summed rating for a chunk (0 if none).
func (r *Repository) GetChunkFeedbackScore(ctx context.Context, chunkID string) (float64, error) {
	var score float64
	err := r.db.conn.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(rating), 0) FROM feedback WHERE chunk_id = ?`, chunkID).Scan(&score)
	if err != nil {
		return 0, fmt.Errorf("computing feedback score for chunk %s: %w", chunkID, err)
	}
	return score, nil
}

// RecalculateChunkFeedbackScore recomputes feedback_score for a specific chunk.
// Pass an empty string for chunkID to recalculate ALL chunks (expensive, use
// sparingly).
func (r *Repository) RecalculateChunkFeedbackScore(ctx context.Context, chunkID string) error {
	query := `UPDATE chunks SET feedback_score = COALESCE(
		(SELECT SUM(rating) FROM feedback WHERE feedback.chunk_id = chunks.id), 0)`
	var args []any
	if chunkID != "" {
		query += ` WHERE id = ?`
		args = append(args, chunkID)
	}
	if _, err := r.db.conn.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("recalculating chunk feedback score: %w", err)
	}
	return nil
}
