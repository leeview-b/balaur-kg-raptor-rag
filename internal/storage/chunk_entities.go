package storage

import (
	"context"
	"fmt"
)

const linkChunkEntitySQL = `INSERT OR IGNORE INTO chunk_entities (chunk_id, entity_id) VALUES (?, ?)`

// LinkChunkEntity records that a chunk mentions an entity, using INSERT OR
// IGNORE to skip duplicates.
func (r *Repository) LinkChunkEntity(ctx context.Context, chunkID, entityID string) error {
	if _, err := r.db.conn.ExecContext(ctx, linkChunkEntitySQL, chunkID, entityID); err != nil {
		return fmt.Errorf("linking chunk %s to entity %s: %w", chunkID, entityID, err)
	}
	return nil
}

// LinkChunkEntities records multiple chunk-entity links in a single transaction.
func (r *Repository) LinkChunkEntities(ctx context.Context, links []ChunkEntity) error {
	if len(links) == 0 {
		return nil
	}
	tx, err := r.db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, linkChunkEntitySQL)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for _, link := range links {
		if _, err := stmt.ExecContext(ctx, link.ChunkID, link.EntityID); err != nil {
			return fmt.Errorf("linking chunk %s to entity %s: %w", link.ChunkID, link.EntityID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing chunk-entity links: %w", err)
	}
	return nil
}

// GetEntitiesByChunk returns the entities mentioned in a chunk.
func (r *Repository) GetEntitiesByChunk(ctx context.Context, chunkID string) ([]Entity, error) {
	return r.queryEntities(ctx,
		`JOIN chunk_entities ce ON ce.entity_id = entities.id WHERE ce.chunk_id = ? ORDER BY entities.name`,
		chunkID)
}

// GetChunksByEntity returns the chunks that mention an entity.
func (r *Repository) GetChunksByEntity(ctx context.Context, entityID string) ([]Chunk, error) {
	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT c.id, c.document_id, c.content, c.section, c.token_count, c.embedding,
		        c.embed_dim, c.position, c.raptor_level, c.cluster_id, c.feedback_score, c.created_at
		 FROM chunks c
		 JOIN chunk_entities ce ON ce.chunk_id = c.id
		 WHERE ce.entity_id = ?
		 ORDER BY c.position`, entityID)
	if err != nil {
		return nil, fmt.Errorf("querying chunks for entity %s: %w", entityID, err)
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
