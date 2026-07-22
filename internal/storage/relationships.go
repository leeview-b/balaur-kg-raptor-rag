package storage

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

// RelationshipWithEntity pairs a relationship with the entity on its far end
// (relative to the entity being queried) and the traversal direction.
type RelationshipWithEntity struct {
	Relationship
	ConnectedEntity Entity `json:"connected_entity"`
	Direction       string `json:"direction"` // "outgoing" or "incoming"
}

const relationshipColumns = `id, source_id, target_id, rel_type, description, weight, created_at`

func scanRelationship(s scanner) (Relationship, error) {
	var rel Relationship
	var desc sql.NullString
	err := s.Scan(&rel.ID, &rel.SourceID, &rel.TargetID, &rel.RelType, &desc, &rel.Weight, &rel.CreatedAt)
	if err != nil {
		return Relationship{}, err
	}
	rel.Description = desc.String
	return rel, nil
}

const insertRelationshipSQL = `INSERT OR IGNORE INTO relationships
	(id, source_id, target_id, rel_type, description, weight)
	VALUES (?, ?, ?, ?, ?, ?)`

func relationshipInsertArgs(rel *Relationship) []any {
	return []any{rel.ID, rel.SourceID, rel.TargetID, rel.RelType,
		nullString(rel.Description), rel.Weight}
}

// InsertRelationship stores an edge, using INSERT OR IGNORE to skip duplicate
// (source_id, target_id, rel_type) combinations. A zero weight defaults to 1.0.
func (r *Repository) InsertRelationship(ctx context.Context, rel *Relationship) error {
	if rel.ID == "" {
		rel.ID = uuid.New().String()
	}
	if rel.Weight == 0 {
		rel.Weight = 1.0
	}
	if _, err := r.db.conn.ExecContext(ctx, insertRelationshipSQL, relationshipInsertArgs(rel)...); err != nil {
		return fmt.Errorf("inserting relationship %s: %w", rel.ID, err)
	}
	return nil
}

// InsertRelationships stores multiple edges in a single transaction, skipping
// duplicates via INSERT OR IGNORE.
func (r *Repository) InsertRelationships(ctx context.Context, rels []Relationship) error {
	if len(rels) == 0 {
		return nil
	}
	tx, err := r.db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, insertRelationshipSQL)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for i := range rels {
		rel := &rels[i]
		if rel.ID == "" {
			rel.ID = uuid.New().String()
		}
		if rel.Weight == 0 {
			rel.Weight = 1.0
		}
		if _, err := stmt.ExecContext(ctx, relationshipInsertArgs(rel)...); err != nil {
			return fmt.Errorf("inserting relationship %s: %w", rel.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing relationships: %w", err)
	}
	slog.Info("batch inserted relationships", "count", len(rels))
	return nil
}

func (r *Repository) queryRelationships(ctx context.Context, where string, args ...any) ([]Relationship, error) {
	rows, err := r.db.conn.QueryContext(ctx, `SELECT `+relationshipColumns+` FROM relationships `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("querying relationships: %w", err)
	}
	defer rows.Close()

	var rels []Relationship
	for rows.Next() {
		rel, err := scanRelationship(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning relationship: %w", err)
		}
		rels = append(rels, rel)
	}
	return rels, rows.Err()
}

// GetRelationshipsBySource returns all relationships originating at sourceID.
func (r *Repository) GetRelationshipsBySource(ctx context.Context, sourceID string) ([]Relationship, error) {
	return r.queryRelationships(ctx, `WHERE source_id = ?`, sourceID)
}

// GetRelationshipsByTarget returns all relationships pointing at targetID.
func (r *Repository) GetRelationshipsByTarget(ctx context.Context, targetID string) ([]Relationship, error) {
	return r.queryRelationships(ctx, `WHERE target_id = ?`, targetID)
}

// relationshipWithEntitySQL returns, for a given entity, every relationship it
// participates in along with the entity on the other end and the direction.
const relationshipWithEntitySQL = `
SELECT r.id, r.source_id, r.target_id, r.rel_type, r.description, r.weight, r.created_at,
       e.id, e.stix_id, e.name, e.entity_type, e.description, e.metadata, e.created_at,
       'outgoing' as direction
FROM relationships r
JOIN entities e ON r.target_id = e.id
WHERE r.source_id = ?

UNION ALL

SELECT r.id, r.source_id, r.target_id, r.rel_type, r.description, r.weight, r.created_at,
       e.id, e.stix_id, e.name, e.entity_type, e.description, e.metadata, e.created_at,
       'incoming' as direction
FROM relationships r
JOIN entities e ON r.source_id = e.id
WHERE r.target_id = ?`

// GetRelationshipsByEntity returns all relationships where the entity is either
// source or target, along with the connected entity and traversal direction.
// This is the primary method used by graph traversal.
func (r *Repository) GetRelationshipsByEntity(ctx context.Context, entityID string) ([]RelationshipWithEntity, error) {
	rows, err := r.db.conn.QueryContext(ctx, relationshipWithEntitySQL, entityID, entityID)
	if err != nil {
		return nil, fmt.Errorf("querying relationships for entity %s: %w", entityID, err)
	}
	defer rows.Close()

	var result []RelationshipWithEntity
	for rows.Next() {
		var rwe RelationshipWithEntity
		var relDesc, stixID, entDesc, meta sql.NullString
		err := rows.Scan(
			&rwe.ID, &rwe.SourceID, &rwe.TargetID, &rwe.RelType, &relDesc, &rwe.Weight, &rwe.CreatedAt,
			&rwe.ConnectedEntity.ID, &stixID, &rwe.ConnectedEntity.Name, &rwe.ConnectedEntity.EntityType,
			&entDesc, &meta, &rwe.ConnectedEntity.CreatedAt,
			&rwe.Direction,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning relationship with entity: %w", err)
		}
		rwe.Description = relDesc.String
		rwe.ConnectedEntity.StixID = stixID.String
		rwe.ConnectedEntity.Description = entDesc.String
		rwe.ConnectedEntity.Metadata = meta.String
		result = append(result, rwe)
	}
	return result, rows.Err()
}

// ListAllRelationships returns every relationship in the table in a single
// query. It exists to let the in-memory graph load all edges without the N+1
// query pattern of calling GetRelationshipsByEntity per node.
func (r *Repository) ListAllRelationships(ctx context.Context) ([]Relationship, error) {
	return r.queryRelationships(ctx, ``)
}

// GetRelationshipCount returns the total number of relationships.
func (r *Repository) GetRelationshipCount(ctx context.Context) (int, error) {
	var count int
	if err := r.db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM relationships`).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting relationships: %w", err)
	}
	return count, nil
}
