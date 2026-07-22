package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

const entityColumns = `id, stix_id, name, entity_type, description, metadata, created_at`

func scanEntity(s scanner) (Entity, error) {
	var e Entity
	var stixID, desc, meta sql.NullString
	err := s.Scan(&e.ID, &stixID, &e.Name, &e.EntityType, &desc, &meta, &e.CreatedAt)
	if err != nil {
		return Entity{}, err
	}
	e.StixID = stixID.String
	e.Description = desc.String
	e.Metadata = meta.String
	return e, nil
}

const insertEntitySQL = `INSERT INTO entities
	(id, stix_id, name, entity_type, description, metadata)
	VALUES (?, ?, ?, ?, ?, ?)`

func entityInsertArgs(e *Entity) []any {
	return []any{e.ID, nullString(e.StixID), e.Name, e.EntityType,
		nullString(e.Description), nullString(e.Metadata)}
}

// InsertEntity stores a single entity, generating a UUID when ID is empty.
func (r *Repository) InsertEntity(ctx context.Context, entity *Entity) error {
	if entity.ID == "" {
		entity.ID = uuid.New().String()
	}
	if _, err := r.db.conn.ExecContext(ctx, insertEntitySQL, entityInsertArgs(entity)...); err != nil {
		return fmt.Errorf("inserting entity %s: %w", entity.ID, err)
	}
	return nil
}

// InsertEntities stores multiple entities in a single transaction with a
// prepared statement.
func (r *Repository) InsertEntities(ctx context.Context, entities []Entity) error {
	if len(entities) == 0 {
		return nil
	}
	tx, err := r.db.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, insertEntitySQL)
	if err != nil {
		return fmt.Errorf("preparing statement: %w", err)
	}
	defer stmt.Close()

	for i := range entities {
		e := &entities[i]
		if e.ID == "" {
			e.ID = uuid.New().String()
		}
		if _, err := stmt.ExecContext(ctx, entityInsertArgs(e)...); err != nil {
			return fmt.Errorf("inserting entity %s: %w", e.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing entities: %w", err)
	}
	slog.Info("batch inserted entities", "count", len(entities))
	return nil
}

// GetEntity retrieves an entity by ID.
func (r *Repository) GetEntity(ctx context.Context, id string) (*Entity, error) {
	return r.getEntityBy(ctx, `WHERE id = ?`, id)
}

// GetEntityByStixID retrieves an entity by its STIX identifier.
func (r *Repository) GetEntityByStixID(ctx context.Context, stixID string) (*Entity, error) {
	return r.getEntityBy(ctx, `WHERE stix_id = ?`, stixID)
}

// GetEntityByName retrieves an entity by exact name match (case-insensitive).
func (r *Repository) GetEntityByName(ctx context.Context, name string) (*Entity, error) {
	return r.getEntityBy(ctx, `WHERE name = ? COLLATE NOCASE`, name)
}

// getEntityBy fetches a single entity. The where clause is concatenated into
// the SQL, so callers MUST pass only trusted, constant fragments; the lookup
// value goes through the arg placeholder.
func (r *Repository) getEntityBy(ctx context.Context, where string, arg any) (*Entity, error) {
	row := r.db.conn.QueryRowContext(ctx, `SELECT `+entityColumns+` FROM entities `+where+` LIMIT 1`, arg)
	e, err := scanEntity(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("entity not found (%s %v): %w", where, arg, err)
		}
		return nil, fmt.Errorf("getting entity: %w", err)
	}
	return &e, nil
}

// SearchEntities finds entities whose name contains the search term
// (case-insensitive).
func (r *Repository) SearchEntities(ctx context.Context, searchTerm string, limit int) ([]Entity, error) {
	return r.queryEntities(ctx,
		`WHERE name LIKE ? COLLATE NOCASE ORDER BY name LIMIT ?`,
		"%"+searchTerm+"%", clampLimit(limit))
}

// ListEntities returns entities, optionally filtered by entityType (pass "" for
// all types), paginated by limit/offset.
func (r *Repository) ListEntities(ctx context.Context, entityType string, limit, offset int) ([]Entity, error) {
	where := ``
	var args []any
	if entityType != "" {
		where = `WHERE entity_type = ? `
		args = append(args, entityType)
	}
	where += `ORDER BY name LIMIT ? OFFSET ?`
	args = append(args, clampLimit(limit), offset)
	return r.queryEntities(ctx, where, args...)
}

// queryEntities runs an entity query and collects the results. As with
// queryChunks, the where clause MUST be a trusted, constant SQL fragment;
// dynamic values belong in the args placeholders.
func (r *Repository) queryEntities(ctx context.Context, where string, args ...any) ([]Entity, error) {
	rows, err := r.db.conn.QueryContext(ctx, `SELECT `+entityColumns+` FROM entities `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("querying entities: %w", err)
	}
	defer rows.Close()

	var entities []Entity
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning entity: %w", err)
		}
		entities = append(entities, e)
	}
	return entities, rows.Err()
}

// GetEntityCount returns the number of entities, optionally filtered by
// entityType (pass "" to count all).
func (r *Repository) GetEntityCount(ctx context.Context, entityType string) (int, error) {
	query := `SELECT COUNT(*) FROM entities`
	var args []any
	if entityType != "" {
		query += ` WHERE entity_type = ?`
		args = append(args, entityType)
	}
	var count int
	if err := r.db.conn.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("counting entities: %w", err)
	}
	return count, nil
}
