package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

// Repository provides CRUD access to every table in the storage layer.
//
// Design trade-off: a single Repository with 30+ methods is not ideal in a
// large codebase — production would split this into domain-specific
// repositories (DocumentRepo, EntityRepo, etc.). For a 7-day project, one
// struct avoids premature abstraction and keeps the wiring simple.
type Repository struct {
	db *DB
}

// NewRepository constructs a Repository backed by the given database.
func NewRepository(db *DB) *Repository {
	return &Repository{db: db}
}

// RelationshipWithEntity pairs a relationship with the entity on its far end
// (relative to the entity being queried) and the traversal direction.
type RelationshipWithEntity struct {
	Relationship
	ConnectedEntity Entity `json:"connected_entity"`
	Direction       string `json:"direction"` // "outgoing" or "incoming"
}

// QueryMetrics holds aggregated statistics over the query log.
type QueryMetrics struct {
	TotalQueries      int     `json:"total_queries"`
	AvgInputTokens    float64 `json:"avg_input_tokens"`
	AvgOutputTokens   float64 `json:"avg_output_tokens"`
	AvgTotalTokens    float64 `json:"avg_total_tokens"`
	AvgLatencyMs      float64 `json:"avg_latency_ms"`
	AvgChunksUsed     float64 `json:"avg_chunks_sent"`
	TotalInputTokens  int     `json:"total_input_tokens"`
	TotalOutputTokens int     `json:"total_output_tokens"`
}

// DBStats is a high-level snapshot of row counts, exposed via the health endpoint.
type DBStats struct {
	Documents     int            `json:"documents"`
	Chunks        int            `json:"chunks"`
	Entities      int            `json:"entities"`
	Relationships int            `json:"relationships"`
	Queries       int            `json:"queries"`
	EntityCounts  map[string]int `json:"entity_counts"`
}

// scanner is satisfied by both *sql.Row and *sql.Rows, letting the scan helpers
// serve single-row and multi-row queries alike.
type scanner interface {
	Scan(dest ...any) error
}

// nullString maps an empty string to a SQL NULL and any other value to itself.
// This keeps optional/foreign-key columns NULL rather than storing "" (which
// would break UNIQUE constraints and foreign-key references).
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// clampLimit converts a non-positive limit into SQLite's "no limit" sentinel.
func clampLimit(limit int) int {
	if limit <= 0 {
		return -1
	}
	return limit
}

// ---------------------------------------------------------------------------
// Document methods
// ---------------------------------------------------------------------------

func scanDocument(s scanner) (Document, error) {
	var d Document
	var content sql.NullString
	if err := s.Scan(&d.ID, &d.Filename, &d.DocType, &content, &d.IngestedAt); err != nil {
		return Document{}, err
	}
	d.Content = content.String
	return d, nil
}

// InsertDocument stores a document, generating a UUID when ID is empty.
func (r *Repository) InsertDocument(ctx context.Context, doc *Document) error {
	if doc.ID == "" {
		doc.ID = uuid.New().String()
	}
	_, err := r.db.conn.ExecContext(ctx,
		`INSERT INTO documents (id, filename, doc_type, content) VALUES (?, ?, ?, ?)`,
		doc.ID, doc.Filename, doc.DocType, nullString(doc.Content))
	if err != nil {
		return fmt.Errorf("inserting document %s: %w", doc.ID, err)
	}
	return nil
}

// GetDocument retrieves a document by ID.
func (r *Repository) GetDocument(ctx context.Context, id string) (*Document, error) {
	row := r.db.conn.QueryRowContext(ctx,
		`SELECT id, filename, doc_type, content, ingested_at FROM documents WHERE id = ?`, id)
	doc, err := scanDocument(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("document %s not found: %w", id, err)
		}
		return nil, fmt.Errorf("getting document %s: %w", id, err)
	}
	return &doc, nil
}

// ListDocuments returns documents, optionally filtered by docType (pass "" for
// all types), ordered newest first and paginated by limit/offset.
func (r *Repository) ListDocuments(ctx context.Context, docType string, limit, offset int) ([]Document, error) {
	query := `SELECT id, filename, doc_type, content, ingested_at FROM documents`
	var args []any
	if docType != "" {
		query += ` WHERE doc_type = ?`
		args = append(args, docType)
	}
	query += ` ORDER BY ingested_at DESC, id LIMIT ? OFFSET ?`
	args = append(args, clampLimit(limit), offset)

	rows, err := r.db.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing documents: %w", err)
	}
	defer rows.Close()

	var docs []Document
	for rows.Next() {
		d, err := scanDocument(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning document: %w", err)
		}
		docs = append(docs, d)
	}
	return docs, rows.Err()
}

// DeleteDocument removes a document. Associated chunks, chunk_entities, and
// raptor_clusters are automatically removed via ON DELETE CASCADE in the
// schema.
func (r *Repository) DeleteDocument(ctx context.Context, id string) error {
	_, err := r.db.conn.ExecContext(ctx, `DELETE FROM documents WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("deleting document %s: %w", id, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Chunk methods
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// Entity methods
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// Relationship methods
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// ChunkEntity methods
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// RaptorCluster methods
// ---------------------------------------------------------------------------

// InsertRaptorCluster stores a cluster node, generating a UUID when ID is empty.
func (r *Repository) InsertRaptorCluster(ctx context.Context, cluster *RaptorCluster) error {
	if cluster.ID == "" {
		cluster.ID = uuid.New().String()
	}
	_, err := r.db.conn.ExecContext(ctx,
		`INSERT INTO raptor_clusters (id, document_id, level, parent_id, summary_chunk_id)
		 VALUES (?, ?, ?, ?, ?)`,
		cluster.ID, cluster.DocumentID, cluster.Level,
		nullString(cluster.ParentID), nullString(cluster.SummaryChunkID))
	if err != nil {
		return fmt.Errorf("inserting raptor cluster %s: %w", cluster.ID, err)
	}
	return nil
}

// GetRaptorClustersByDocument returns clusters for a document at a given level.
func (r *Repository) GetRaptorClustersByDocument(ctx context.Context, documentID string, level int) ([]RaptorCluster, error) {
	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT id, document_id, level, parent_id, summary_chunk_id
		 FROM raptor_clusters WHERE document_id = ? AND level = ?`, documentID, level)
	if err != nil {
		return nil, fmt.Errorf("querying raptor clusters: %w", err)
	}
	defer rows.Close()

	var clusters []RaptorCluster
	for rows.Next() {
		var c RaptorCluster
		var parentID, summaryChunkID sql.NullString
		if err := rows.Scan(&c.ID, &c.DocumentID, &c.Level, &parentID, &summaryChunkID); err != nil {
			return nil, fmt.Errorf("scanning raptor cluster: %w", err)
		}
		c.ParentID = parentID.String
		c.SummaryChunkID = summaryChunkID.String
		clusters = append(clusters, c)
	}
	return clusters, rows.Err()
}

// GetChildChunks returns the chunks assigned to a RAPTOR cluster.
func (r *Repository) GetChildChunks(ctx context.Context, clusterID string) ([]Chunk, error) {
	return r.queryChunks(ctx, `WHERE cluster_id = ? ORDER BY position`, clusterID)
}

// ---------------------------------------------------------------------------
// Feedback methods
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// QueryLog methods
// ---------------------------------------------------------------------------

const queryLogColumns = `id, query_text, route, provider, input_tokens, output_tokens,
	chunks_retrieved, chunks_sent, latency_ms, answer, created_at`

func scanQueryLog(s scanner) (QueryLog, error) {
	var q QueryLog
	var answer sql.NullString
	err := s.Scan(&q.ID, &q.QueryText, &q.Route, &q.Provider, &q.InputTokens, &q.OutputTokens,
		&q.ChunksRetrieved, &q.ChunksSent, &q.LatencyMs, &answer, &q.CreatedAt)
	if err != nil {
		return QueryLog{}, err
	}
	q.Answer = answer.String
	return q, nil
}

// InsertQueryLog stores a query record, generating a UUID when ID is empty.
func (r *Repository) InsertQueryLog(ctx context.Context, ql *QueryLog) error {
	if ql.ID == "" {
		ql.ID = uuid.New().String()
	}
	_, err := r.db.conn.ExecContext(ctx,
		`INSERT INTO queries
		 (id, query_text, route, provider, input_tokens, output_tokens,
		  chunks_retrieved, chunks_sent, latency_ms, answer)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ql.ID, ql.QueryText, ql.Route, ql.Provider, ql.InputTokens, ql.OutputTokens,
		ql.ChunksRetrieved, ql.ChunksSent, ql.LatencyMs, nullString(ql.Answer))
	if err != nil {
		return fmt.Errorf("inserting query log %s: %w", ql.ID, err)
	}
	return nil
}

// GetQueryLog retrieves a query record by ID.
func (r *Repository) GetQueryLog(ctx context.Context, id string) (*QueryLog, error) {
	row := r.db.conn.QueryRowContext(ctx, `SELECT `+queryLogColumns+` FROM queries WHERE id = ?`, id)
	q, err := scanQueryLog(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("query log %s not found: %w", id, err)
		}
		return nil, fmt.Errorf("getting query log %s: %w", id, err)
	}
	return &q, nil
}

// ListQueryLogs returns the most recent query records, up to limit.
func (r *Repository) ListQueryLogs(ctx context.Context, limit int) ([]QueryLog, error) {
	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT `+queryLogColumns+` FROM queries ORDER BY created_at DESC, id LIMIT ?`, clampLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("listing query logs: %w", err)
	}
	defer rows.Close()

	var logs []QueryLog
	for rows.Next() {
		q, err := scanQueryLog(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning query log: %w", err)
		}
		logs = append(logs, q)
	}
	return logs, rows.Err()
}

// queryMetricsColumns lists the aggregate expressions shared by the metrics
// queries, in the order scanMetrics expects.
const queryMetricsColumns = `
	COUNT(*) as total_queries,
	COALESCE(AVG(input_tokens), 0) as avg_input_tokens,
	COALESCE(AVG(output_tokens), 0) as avg_output_tokens,
	COALESCE(AVG(input_tokens + output_tokens), 0) as avg_total_tokens,
	COALESCE(AVG(latency_ms), 0) as avg_latency_ms,
	COALESCE(AVG(chunks_sent), 0) as avg_chunks_sent,
	COALESCE(SUM(input_tokens), 0) as total_input_tokens,
	COALESCE(SUM(output_tokens), 0) as total_output_tokens`

func metricsScanArgs(m *QueryMetrics) []any {
	return []any{&m.TotalQueries, &m.AvgInputTokens, &m.AvgOutputTokens, &m.AvgTotalTokens,
		&m.AvgLatencyMs, &m.AvgChunksUsed, &m.TotalInputTokens, &m.TotalOutputTokens}
}

// GetQueryMetrics returns aggregated statistics across all queries.
func (r *Repository) GetQueryMetrics(ctx context.Context) (*QueryMetrics, error) {
	var m QueryMetrics
	row := r.db.conn.QueryRowContext(ctx, `SELECT `+queryMetricsColumns+` FROM queries`)
	if err := row.Scan(metricsScanArgs(&m)...); err != nil {
		return nil, fmt.Errorf("getting query metrics: %w", err)
	}
	return &m, nil
}

// GetQueryMetricsByRoute returns metrics grouped by route (kg-rag, raptor, naive).
func (r *Repository) GetQueryMetricsByRoute(ctx context.Context) (map[string]*QueryMetrics, error) {
	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT route, `+queryMetricsColumns+` FROM queries GROUP BY route`)
	if err != nil {
		return nil, fmt.Errorf("getting query metrics by route: %w", err)
	}
	defer rows.Close()

	result := make(map[string]*QueryMetrics)
	for rows.Next() {
		var route string
		var m QueryMetrics
		dest := append([]any{&route}, metricsScanArgs(&m)...)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning route metrics: %w", err)
		}
		result[route] = &m
	}
	return result, rows.Err()
}

// ---------------------------------------------------------------------------
// Stats
// ---------------------------------------------------------------------------

// GetStats returns row counts across the main tables plus a per-type entity
// breakdown, used by the health endpoint.
func (r *Repository) GetStats(ctx context.Context) (*DBStats, error) {
	stats := &DBStats{EntityCounts: make(map[string]int)}

	counts := []struct {
		table string
		dest  *int
	}{
		{"documents", &stats.Documents},
		{"chunks", &stats.Chunks},
		{"entities", &stats.Entities},
		{"relationships", &stats.Relationships},
		{"queries", &stats.Queries},
	}
	for _, c := range counts {
		if err := r.db.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+c.table).Scan(c.dest); err != nil {
			return nil, fmt.Errorf("counting %s: %w", c.table, err)
		}
	}

	rows, err := r.db.conn.QueryContext(ctx,
		`SELECT entity_type, COUNT(*) FROM entities GROUP BY entity_type`)
	if err != nil {
		return nil, fmt.Errorf("counting entities by type: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var entityType string
		var count int
		if err := rows.Scan(&entityType, &count); err != nil {
			return nil, fmt.Errorf("scanning entity count: %w", err)
		}
		stats.EntityCounts[entityType] = count
	}
	return stats, rows.Err()
}
