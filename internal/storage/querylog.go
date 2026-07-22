package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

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
// queries, in the order metricsScanArgs expects.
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
