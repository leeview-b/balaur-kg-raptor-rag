package storage

// Repository provides CRUD access to every table in the storage layer. Its
// methods are organized by domain across sibling files in this package —
// documents.go, chunks.go, entities.go, relationships.go, chunk_entities.go,
// raptor_clusters.go, feedback.go, querylog.go, and stats.go — all hanging off
// this one struct.
//
// Design trade-off: a single Repository with 30+ methods is not ideal in a
// large codebase — production would split this into domain-specific
// repositories (DocumentRepo, EntityRepo, etc.) with their own interfaces. For
// this project, one struct with per-domain files avoids premature abstraction
// while keeping each file focused and the wiring simple.
type Repository struct {
	db *DB
}

// NewRepository constructs a Repository backed by the given database.
func NewRepository(db *DB) *Repository {
	return &Repository{db: db}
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
