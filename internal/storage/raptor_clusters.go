package storage

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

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

// UpdateRaptorClusterSummary sets a cluster's summary_chunk_id. It is called
// after summary chunks are inserted and embedded, so the FK to chunks(id)
// resolves.
func (r *Repository) UpdateRaptorClusterSummary(ctx context.Context, clusterID, summaryChunkID string) error {
	_, err := r.db.conn.ExecContext(ctx,
		`UPDATE raptor_clusters SET summary_chunk_id = ? WHERE id = ?`,
		nullString(summaryChunkID), clusterID)
	if err != nil {
		return fmt.Errorf("updating summary chunk for cluster %s: %w", clusterID, err)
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
