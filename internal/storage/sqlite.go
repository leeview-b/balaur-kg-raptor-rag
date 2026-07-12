// Package storage implements balaur's SQLite persistence layer: connection
// setup, schema migration, model structs, and a repository exposing CRUD
// operations for documents, chunks, the knowledge graph, RAPTOR clusters,
// feedback, and query metrics.
package storage

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// DB wraps a *sql.DB connection to the SQLite database. The conn field is
// unexported; Repository accesses it directly because it lives in the same
// package, so no getter is needed.
type DB struct {
	conn *sql.DB
}

// maxOpenConns bounds the connection pool for file-backed databases. WAL mode
// allows many concurrent readers alongside a single writer, so a pool improves
// throughput for the concurrent HTTP handlers and worker-pool ingestion in
// later phases.
const maxOpenConns = 16

// pragmas tune SQLite for concurrent read/write performance and enforce foreign
// key constraints. journal_mode and synchronous are persistent database
// properties, but foreign_keys and busy_timeout are per-connection — so for
// pooled (file-backed) databases these are set via DSN parameters instead (see
// fileDSN), ensuring every connection the pool opens is configured identically.
const pragmas = `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA foreign_keys=ON;
PRAGMA busy_timeout=5000;
`

// fileDSN builds a go-sqlite3 DSN that applies the connection-scoped pragmas to
// every pooled connection.
func fileDSN(dbPath string) string {
	return "file:" + dbPath +
		"?_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=on&_busy_timeout=5000"
}

// isMemoryDB reports whether dbPath refers to an in-memory database, which must
// be served by a single connection so its schema stays visible across queries.
func isMemoryDB(dbPath string) bool {
	return dbPath == ":memory:" || strings.Contains(dbPath, ":memory:") ||
		strings.Contains(dbPath, "mode=memory")
}

// schema contains all CREATE TABLE and CREATE INDEX statements. Every
// statement uses IF NOT EXISTS so NewDB is idempotent. Tables are declared in
// foreign-key dependency order.
const schema = `
-- Documents (both STIX source and Markdown reports)
CREATE TABLE IF NOT EXISTS documents (
    id          TEXT PRIMARY KEY,
    filename    TEXT NOT NULL,
    doc_type    TEXT NOT NULL CHECK(doc_type IN ('stix', 'markdown')),
    content     TEXT,
    ingested_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Chunks (from Markdown reports and STIX entity descriptions)
CREATE TABLE IF NOT EXISTS chunks (
    id              TEXT PRIMARY KEY,
    document_id     TEXT NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    content         TEXT NOT NULL,
    section         TEXT,
    token_count     INTEGER NOT NULL,
    embedding       BLOB,
    embed_dim       INTEGER,
    position        INTEGER NOT NULL,
    raptor_level    INTEGER DEFAULT 0,
    cluster_id      TEXT,
    feedback_score  REAL DEFAULT 0.0,
    created_at      DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Entities (knowledge graph nodes)
CREATE TABLE IF NOT EXISTS entities (
    id          TEXT PRIMARY KEY,
    stix_id     TEXT UNIQUE,
    name        TEXT NOT NULL,
    entity_type TEXT NOT NULL CHECK(entity_type IN (
        'THREAT_ACTOR', 'TECHNIQUE', 'MALWARE', 'TOOL',
        'MITIGATION', 'CAMPAIGN', 'CVE', 'ASSET', 'IOC', 'TTP'
    )),
    description TEXT,
    metadata    TEXT,
    created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Relationships (knowledge graph edges)
CREATE TABLE IF NOT EXISTS relationships (
    id          TEXT PRIMARY KEY,
    source_id   TEXT NOT NULL REFERENCES entities(id),
    target_id   TEXT NOT NULL REFERENCES entities(id),
    rel_type    TEXT NOT NULL CHECK(rel_type IN (
        'USES', 'MITIGATES', 'ATTRIBUTED_TO', 'TARGETS',
        'SUBTECHNIQUE_OF', 'REVOKED_BY', 'RELATES_TO',
        'EXPLOITS', 'DELIVERS', 'DROPS'
    )),
    description TEXT,
    weight      REAL DEFAULT 1.0,
    created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(source_id, target_id, rel_type)
);

-- Chunk-Entity links (which chunks mention which entities)
CREATE TABLE IF NOT EXISTS chunk_entities (
    chunk_id    TEXT NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
    entity_id   TEXT NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    PRIMARY KEY (chunk_id, entity_id)
);

-- RAPTOR cluster hierarchy
CREATE TABLE IF NOT EXISTS raptor_clusters (
    id               TEXT PRIMARY KEY,
    document_id      TEXT NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    level            INTEGER NOT NULL,
    parent_id        TEXT REFERENCES raptor_clusters(id),
    summary_chunk_id TEXT REFERENCES chunks(id) ON DELETE SET NULL
);

-- Feedback
CREATE TABLE IF NOT EXISTS feedback (
    id          TEXT PRIMARY KEY,
    query_id    TEXT NOT NULL,
    chunk_id    TEXT,
    rating      INTEGER NOT NULL CHECK(rating IN (1, -1)),
    comment     TEXT,
    created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Query log (for metrics)
CREATE TABLE IF NOT EXISTS queries (
    id               TEXT PRIMARY KEY,
    query_text       TEXT NOT NULL,
    route            TEXT NOT NULL CHECK(route IN ('kg-rag', 'raptor', 'naive')),
    provider         TEXT NOT NULL,
    input_tokens     INTEGER NOT NULL,
    output_tokens    INTEGER NOT NULL,
    chunks_retrieved INTEGER NOT NULL,
    chunks_sent      INTEGER NOT NULL,
    latency_ms       INTEGER NOT NULL,
    answer           TEXT,
    created_at       DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Indexes for performance
CREATE INDEX IF NOT EXISTS idx_chunks_document ON chunks(document_id);
CREATE INDEX IF NOT EXISTS idx_chunks_raptor ON chunks(raptor_level, cluster_id);
CREATE INDEX IF NOT EXISTS idx_entities_type ON entities(entity_type);
CREATE INDEX IF NOT EXISTS idx_entities_name ON entities(name);
CREATE INDEX IF NOT EXISTS idx_relationships_source ON relationships(source_id);
CREATE INDEX IF NOT EXISTS idx_relationships_target ON relationships(target_id);
CREATE INDEX IF NOT EXISTS idx_chunk_entities_entity ON chunk_entities(entity_id);
CREATE INDEX IF NOT EXISTS idx_feedback_query ON feedback(query_id);
CREATE INDEX IF NOT EXISTS idx_feedback_chunk ON feedback(chunk_id);
CREATE INDEX IF NOT EXISTS idx_queries_route ON queries(route);
`

// NewDB opens (or creates) a SQLite database at the given path, applies the
// performance pragmas, and runs schema migrations. Pass ":memory:" for an
// ephemeral database, which is used by the test suite.
//
// In-memory databases are pinned to a single connection so their schema stays
// visible across queries. File-backed databases use a connection pool with the
// per-connection pragmas supplied via the DSN, so every pooled connection is
// configured identically and WAL's concurrent readers can be exploited.
func NewDB(dbPath string) (*DB, error) {
	memory := isMemoryDB(dbPath)

	dsn := dbPath
	if !memory {
		dsn = fileDSN(dbPath)
	}

	conn, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite database %q: %w", dbPath, err)
	}

	if memory {
		conn.SetMaxOpenConns(1)
		// Bare ":memory:" takes no DSN parameters, so apply pragmas directly on
		// the single connection.
		if _, err := conn.Exec(pragmas); err != nil {
			conn.Close()
			return nil, fmt.Errorf("applying pragmas: %w", err)
		}
	} else {
		conn.SetMaxOpenConns(maxOpenConns)
		// Pragmas are applied per-connection via the DSN; ping to surface any
		// connection error eagerly rather than on first query.
		if err := conn.Ping(); err != nil {
			conn.Close()
			return nil, fmt.Errorf("connecting to sqlite database %q: %w", dbPath, err)
		}
	}

	if _, err := conn.Exec(schema); err != nil {
		conn.Close()
		return nil, fmt.Errorf("creating schema: %w", err)
	}

	slog.Info("sqlite database initialized", "path", dbPath, "pooled", !memory)
	return &DB{conn: conn}, nil
}

// Close closes the underlying database connection.
func (db *DB) Close() error {
	return db.conn.Close()
}
