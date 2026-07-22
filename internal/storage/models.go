package storage

import (
	"encoding/binary"
	"math"
	"time"
)

// Document is a source document, either a STIX bundle or a Markdown report.
type Document struct {
	ID         string    `json:"id"`
	Filename   string    `json:"filename"`
	DocType    string    `json:"doc_type"`
	Content    string    `json:"content,omitempty"`
	IngestedAt time.Time `json:"ingested_at"`
}

// Chunk is a unit of text derived from a document, optionally carrying an
// embedding vector and RAPTOR clustering metadata.
type Chunk struct {
	ID         string `json:"id"`
	DocumentID string `json:"document_id"`
	Content    string `json:"content"`
	Section    string `json:"section,omitempty"`
	// TokenCount carries two different measures depending on the chunk's origin:
	// for level-0 chunks (Markdown + STIX entity descriptions) it is a word-count
	// proxy (len(strings.Fields)); for level-1 RAPTOR summaries it is the LLM's
	// reported OutputTokens. Treat it as approximate, and do not assume a single
	// tokenizer, when budgeting context downstream.
	TokenCount    int       `json:"token_count"`
	Embedding     []byte    `json:"-"`
	EmbedDim      int       `json:"embed_dim"`
	Position      int       `json:"position"`
	RaptorLevel   int       `json:"raptor_level"`
	ClusterID     string    `json:"cluster_id,omitempty"`
	FeedbackScore float64   `json:"feedback_score"`
	CreatedAt     time.Time `json:"created_at"`
}

// Entity is a knowledge graph node (threat actor, technique, malware, etc.).
type Entity struct {
	ID          string    `json:"id"`
	StixID      string    `json:"stix_id,omitempty"`
	Name        string    `json:"name"`
	EntityType  string    `json:"entity_type"`
	Description string    `json:"description,omitempty"`
	Metadata    string    `json:"metadata,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Relationship is a directed, typed edge between two entities.
type Relationship struct {
	ID          string    `json:"id"`
	SourceID    string    `json:"source_id"`
	TargetID    string    `json:"target_id"`
	RelType     string    `json:"rel_type"`
	Description string    `json:"description,omitempty"`
	Weight      float64   `json:"weight"`
	CreatedAt   time.Time `json:"created_at"`
}

// ChunkEntity links a chunk to an entity it mentions.
type ChunkEntity struct {
	ChunkID  string `json:"chunk_id"`
	EntityID string `json:"entity_id"`
}

// RaptorCluster is a node in the RAPTOR summary hierarchy for a document.
type RaptorCluster struct {
	ID             string `json:"id"`
	DocumentID     string `json:"document_id"`
	Level          int    `json:"level"`
	ParentID       string `json:"parent_id,omitempty"`
	SummaryChunkID string `json:"summary_chunk_id,omitempty"`
}

// Feedback is a user rating (thumbs up/down) tied to a query and optional chunk.
type Feedback struct {
	ID        string    `json:"id"`
	QueryID   string    `json:"query_id"`
	ChunkID   string    `json:"chunk_id,omitempty"`
	Rating    int       `json:"rating"`
	Comment   string    `json:"comment,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// QueryLog is a record of a single answered query, used for metrics.
type QueryLog struct {
	ID              string    `json:"id"`
	QueryText       string    `json:"query_text"`
	Route           string    `json:"route"`
	Provider        string    `json:"provider"`
	InputTokens     int       `json:"input_tokens"`
	OutputTokens    int       `json:"output_tokens"`
	ChunksRetrieved int       `json:"chunks_retrieved"`
	ChunksSent      int       `json:"chunks_sent"`
	LatencyMs       int       `json:"latency_ms"`
	Answer          string    `json:"answer,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// SerializeEmbedding converts a float64 slice to a little-endian byte slice for
// storage in a SQLite BLOB column.
func SerializeEmbedding(v []float64) []byte {
	buf := make([]byte, len(v)*8)
	for i, f := range v {
		binary.LittleEndian.PutUint64(buf[i*8:], math.Float64bits(f))
	}
	return buf
}

// DeserializeEmbedding converts a SQLite BLOB back into a float64 slice of the
// given dimension.
func DeserializeEmbedding(b []byte, dim int) []float64 {
	v := make([]float64, dim)
	for i := range v {
		v[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[i*8:]))
	}
	return v
}
