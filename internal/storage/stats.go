package storage

import (
	"context"
	"fmt"
)

// DBStats is a high-level snapshot of row counts, exposed via the health endpoint.
type DBStats struct {
	Documents     int            `json:"documents"`
	Chunks        int            `json:"chunks"`
	Entities      int            `json:"entities"`
	Relationships int            `json:"relationships"`
	Queries       int            `json:"queries"`
	EntityCounts  map[string]int `json:"entity_counts"`
}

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
