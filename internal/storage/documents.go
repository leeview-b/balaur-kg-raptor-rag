package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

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
