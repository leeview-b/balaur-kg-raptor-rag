package storage

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestRepo creates a fresh in-memory database and repository for a test,
// registering cleanup to close the connection.
func newTestRepo(t *testing.T) *Repository {
	t.Helper()
	db, err := NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return NewRepository(db)
}

// insertTestDocument inserts a document and returns its generated ID.
func insertTestDocument(t *testing.T, r *Repository, docType string) string {
	t.Helper()
	doc := &Document{Filename: "report.md", DocType: docType, Content: "body"}
	if err := r.InsertDocument(context.Background(), doc); err != nil {
		t.Fatalf("InsertDocument: %v", err)
	}
	return doc.ID
}

func TestNewDB_CreatesSchema(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	want := []string{
		"documents", "chunks", "entities", "relationships",
		"chunk_entities", "raptor_clusters", "feedback", "queries",
	}
	for _, table := range want {
		var name string
		err := r.db.conn.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&name)
		if err != nil {
			t.Errorf("table %q not found: %v", table, err)
		}
	}
}

// TestNewDB_FileBackedPoolPragmas exercises the pooled (file-backed) code path
// and confirms the per-connection pragmas supplied via the DSN take effect:
// WAL journaling and enforced foreign keys (proven by a cascading delete).
func TestNewDB_FileBackedPoolPragmas(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "balaur_test.db")
	db, err := NewDB(dbPath)
	if err != nil {
		t.Fatalf("NewDB(file): %v", err)
	}
	t.Cleanup(func() { db.Close() })

	var journalMode string
	if err := db.conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Errorf("expected WAL journal mode, got %q", journalMode)
	}

	var fk int
	if err := db.conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Errorf("expected foreign_keys ON (1), got %d", fk)
	}

	// Foreign keys enforced end-to-end: deleting a document must cascade to its
	// chunks, which only happens when foreign_keys is ON.
	r := NewRepository(db)
	docID := insertTestDocument(t, r, "markdown")
	if err := r.InsertChunk(ctx, &Chunk{DocumentID: docID, Content: "c", TokenCount: 1, Position: 0}); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	if err := r.DeleteDocument(ctx, docID); err != nil {
		t.Fatalf("DeleteDocument: %v", err)
	}
	chunks, err := r.GetChunksByDocument(ctx, docID)
	if err != nil {
		t.Fatalf("GetChunksByDocument: %v", err)
	}
	if len(chunks) != 0 {
		t.Errorf("expected cascade delete to remove chunks, got %d", len(chunks))
	}
}

func TestInsertAndGetDocument(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	doc := &Document{Filename: "apt29.md", DocType: "markdown", Content: "hello world"}
	if err := r.InsertDocument(ctx, doc); err != nil {
		t.Fatalf("InsertDocument: %v", err)
	}
	if doc.ID == "" {
		t.Fatal("expected generated ID, got empty")
	}

	got, err := r.GetDocument(ctx, doc.ID)
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	if got.ID != doc.ID || got.Filename != "apt29.md" || got.DocType != "markdown" || got.Content != "hello world" {
		t.Errorf("document mismatch: got %+v", got)
	}
	if got.IngestedAt.IsZero() {
		t.Error("expected ingested_at to be set")
	}
}

func TestListDocuments_FilterByType(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		insertTestDocument(t, r, "stix")
	}
	for i := 0; i < 2; i++ {
		insertTestDocument(t, r, "markdown")
	}

	stix, err := r.ListDocuments(ctx, "stix", 100, 0)
	if err != nil {
		t.Fatalf("ListDocuments stix: %v", err)
	}
	if len(stix) != 3 {
		t.Errorf("expected 3 stix docs, got %d", len(stix))
	}

	md, err := r.ListDocuments(ctx, "markdown", 100, 0)
	if err != nil {
		t.Fatalf("ListDocuments markdown: %v", err)
	}
	if len(md) != 2 {
		t.Errorf("expected 2 markdown docs, got %d", len(md))
	}

	all, err := r.ListDocuments(ctx, "", 100, 0)
	if err != nil {
		t.Fatalf("ListDocuments all: %v", err)
	}
	if len(all) != 5 {
		t.Errorf("expected 5 total docs, got %d", len(all))
	}
}

func TestInsertAndGetEntity(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	ent := &Entity{
		StixID:      "intrusion-set--abc",
		Name:        "APT29",
		EntityType:  "THREAT_ACTOR",
		Description: "Cozy Bear",
	}
	if err := r.InsertEntity(ctx, ent); err != nil {
		t.Fatalf("InsertEntity: %v", err)
	}

	byID, err := r.GetEntity(ctx, ent.ID)
	if err != nil {
		t.Fatalf("GetEntity: %v", err)
	}
	if byID.Name != "APT29" || byID.StixID != "intrusion-set--abc" || byID.Description != "Cozy Bear" {
		t.Errorf("entity mismatch: got %+v", byID)
	}

	byName, err := r.GetEntityByName(ctx, "apt29") // case-insensitive
	if err != nil {
		t.Fatalf("GetEntityByName: %v", err)
	}
	if byName.ID != ent.ID {
		t.Errorf("GetEntityByName returned wrong entity: %+v", byName)
	}

	byStix, err := r.GetEntityByStixID(ctx, "intrusion-set--abc")
	if err != nil {
		t.Fatalf("GetEntityByStixID: %v", err)
	}
	if byStix.ID != ent.ID {
		t.Errorf("GetEntityByStixID returned wrong entity: %+v", byStix)
	}
}

func TestSearchEntities(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	names := []string{"APT29", "APT28", "FIN6"}
	for _, n := range names {
		if err := r.InsertEntity(ctx, &Entity{Name: n, EntityType: "THREAT_ACTOR"}); err != nil {
			t.Fatalf("InsertEntity %s: %v", n, err)
		}
	}

	apt, err := r.SearchEntities(ctx, "APT", 10)
	if err != nil {
		t.Fatalf("SearchEntities APT: %v", err)
	}
	if len(apt) != 2 {
		t.Errorf("expected 2 APT results, got %d", len(apt))
	}

	fin, err := r.SearchEntities(ctx, "fin", 10) // case-insensitive
	if err != nil {
		t.Fatalf("SearchEntities fin: %v", err)
	}
	if len(fin) != 1 {
		t.Errorf("expected 1 FIN result, got %d", len(fin))
	}
}

func TestInsertAndGetRelationship(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	src := &Entity{Name: "APT29", EntityType: "THREAT_ACTOR"}
	tgt := &Entity{Name: "Cobalt Strike", EntityType: "TOOL"}
	mustInsertEntity(t, r, src)
	mustInsertEntity(t, r, tgt)

	rel := &Relationship{SourceID: src.ID, TargetID: tgt.ID, RelType: "USES"}
	if err := r.InsertRelationship(ctx, rel); err != nil {
		t.Fatalf("InsertRelationship: %v", err)
	}
	if rel.Weight != 1.0 {
		t.Errorf("expected default weight 1.0, got %v", rel.Weight)
	}

	bySrc, err := r.GetRelationshipsBySource(ctx, src.ID)
	if err != nil {
		t.Fatalf("GetRelationshipsBySource: %v", err)
	}
	if len(bySrc) != 1 || bySrc[0].TargetID != tgt.ID {
		t.Errorf("unexpected source relationships: %+v", bySrc)
	}

	byTgt, err := r.GetRelationshipsByTarget(ctx, tgt.ID)
	if err != nil {
		t.Fatalf("GetRelationshipsByTarget: %v", err)
	}
	if len(byTgt) != 1 || byTgt[0].SourceID != src.ID {
		t.Errorf("unexpected target relationships: %+v", byTgt)
	}
}

func TestGetRelationshipsByEntity(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	a := &Entity{Name: "EntityA", EntityType: "THREAT_ACTOR"}
	b := &Entity{Name: "EntityB", EntityType: "MALWARE"}
	mustInsertEntity(t, r, a)
	mustInsertEntity(t, r, b)

	if err := r.InsertRelationship(ctx, &Relationship{SourceID: a.ID, TargetID: b.ID, RelType: "USES"}); err != nil {
		t.Fatalf("InsertRelationship: %v", err)
	}

	aRels, err := r.GetRelationshipsByEntity(ctx, a.ID)
	if err != nil {
		t.Fatalf("GetRelationshipsByEntity(a): %v", err)
	}
	if len(aRels) != 1 {
		t.Fatalf("expected 1 relationship for A, got %d", len(aRels))
	}
	if aRels[0].Direction != "outgoing" {
		t.Errorf("expected outgoing for A, got %q", aRels[0].Direction)
	}
	if aRels[0].ConnectedEntity.ID != b.ID || aRels[0].ConnectedEntity.Name != "EntityB" {
		t.Errorf("connected entity for A wrong: %+v", aRels[0].ConnectedEntity)
	}

	bRels, err := r.GetRelationshipsByEntity(ctx, b.ID)
	if err != nil {
		t.Fatalf("GetRelationshipsByEntity(b): %v", err)
	}
	if len(bRels) != 1 {
		t.Fatalf("expected 1 relationship for B, got %d", len(bRels))
	}
	if bRels[0].Direction != "incoming" {
		t.Errorf("expected incoming for B, got %q", bRels[0].Direction)
	}
	if bRels[0].ConnectedEntity.ID != a.ID || bRels[0].ConnectedEntity.Name != "EntityA" {
		t.Errorf("connected entity for B wrong: %+v", bRels[0].ConnectedEntity)
	}
}

func TestRelationshipUniqueConstraint(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	a := &Entity{Name: "A", EntityType: "THREAT_ACTOR"}
	b := &Entity{Name: "B", EntityType: "MALWARE"}
	mustInsertEntity(t, r, a)
	mustInsertEntity(t, r, b)

	rel1 := &Relationship{SourceID: a.ID, TargetID: b.ID, RelType: "USES"}
	rel2 := &Relationship{SourceID: a.ID, TargetID: b.ID, RelType: "USES"}
	if err := r.InsertRelationship(ctx, rel1); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := r.InsertRelationship(ctx, rel2); err != nil {
		t.Fatalf("duplicate insert should be ignored, got error: %v", err)
	}

	count, err := r.GetRelationshipCount(ctx)
	if err != nil {
		t.Fatalf("GetRelationshipCount: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 relationship after duplicate insert, got %d", count)
	}
}

func TestSerializeDeserializeEmbedding(t *testing.T) {
	in := []float64{0.1, 0.2, 0.3, -0.5, 1.0}
	out := DeserializeEmbedding(SerializeEmbedding(in), len(in))
	if len(out) != len(in) {
		t.Fatalf("length mismatch: got %d want %d", len(out), len(in))
	}
	for i := range in {
		if math.Abs(in[i]-out[i]) > 1e-12 {
			t.Errorf("value %d mismatch: got %v want %v", i, out[i], in[i])
		}
	}
}

func TestInsertChunksWithEmbeddings(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	vecs := [][]float64{
		{0.1, 0.2, 0.3},
		{-0.4, 0.5, -0.6},
	}
	chunks := make([]Chunk, len(vecs))
	for i, v := range vecs {
		chunks[i] = Chunk{
			DocumentID: docID,
			Content:    "chunk content",
			TokenCount: 3,
			Position:   i,
			Embedding:  SerializeEmbedding(v),
			EmbedDim:   len(v),
		}
	}
	if err := r.InsertChunks(ctx, chunks); err != nil {
		t.Fatalf("InsertChunks: %v", err)
	}

	got, err := r.GetAllChunksWithEmbeddings(ctx)
	if err != nil {
		t.Fatalf("GetAllChunksWithEmbeddings: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 embedded chunks, got %d", len(got))
	}

	// Match returned chunks back to input vectors by content position.
	byPos := map[int][]float64{}
	for _, c := range got {
		byPos[c.Position] = DeserializeEmbedding(c.Embedding, c.EmbedDim)
	}
	for i, want := range vecs {
		out := byPos[i]
		if len(out) != len(want) {
			t.Fatalf("chunk %d dim mismatch: got %d want %d", i, len(out), len(want))
		}
		for j := range want {
			if math.Abs(out[j]-want[j]) > 1e-12 {
				t.Errorf("chunk %d value %d mismatch: got %v want %v", i, j, out[j], want[j])
			}
		}
	}
}

func TestChunkEntityLinks(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	chunk := &Chunk{DocumentID: docID, Content: "mentions APT29", TokenCount: 3, Position: 0}
	if err := r.InsertChunk(ctx, chunk); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	ent := &Entity{Name: "APT29", EntityType: "THREAT_ACTOR"}
	mustInsertEntity(t, r, ent)

	if err := r.LinkChunkEntity(ctx, chunk.ID, ent.ID); err != nil {
		t.Fatalf("LinkChunkEntity: %v", err)
	}
	// Duplicate link should be ignored.
	if err := r.LinkChunkEntity(ctx, chunk.ID, ent.ID); err != nil {
		t.Fatalf("duplicate LinkChunkEntity: %v", err)
	}

	ents, err := r.GetEntitiesByChunk(ctx, chunk.ID)
	if err != nil {
		t.Fatalf("GetEntitiesByChunk: %v", err)
	}
	if len(ents) != 1 || ents[0].ID != ent.ID {
		t.Errorf("expected 1 entity for chunk, got %+v", ents)
	}

	chunks, err := r.GetChunksByEntity(ctx, ent.ID)
	if err != nil {
		t.Fatalf("GetChunksByEntity: %v", err)
	}
	if len(chunks) != 1 || chunks[0].ID != chunk.ID {
		t.Errorf("expected 1 chunk for entity, got %+v", chunks)
	}
}

func TestFeedbackAndScoreRecalculation(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	chunk := &Chunk{DocumentID: docID, Content: "answer source", TokenCount: 2, Position: 0}
	if err := r.InsertChunk(ctx, chunk); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}

	// Two positive, one negative → net score +1.
	ratings := []int{1, 1, -1}
	for _, rating := range ratings {
		fb := &Feedback{QueryID: "q1", ChunkID: chunk.ID, Rating: rating}
		if err := r.InsertFeedback(ctx, fb); err != nil {
			t.Fatalf("InsertFeedback: %v", err)
		}
	}

	if err := r.RecalculateChunkFeedbackScore(ctx, chunk.ID); err != nil {
		t.Fatalf("RecalculateChunkFeedbackScore: %v", err)
	}

	got, err := r.GetChunk(ctx, chunk.ID)
	if err != nil {
		t.Fatalf("GetChunk: %v", err)
	}
	if got.FeedbackScore != 1.0 {
		t.Errorf("expected feedback_score 1.0, got %v", got.FeedbackScore)
	}

	score, err := r.GetChunkFeedbackScore(ctx, chunk.ID)
	if err != nil {
		t.Fatalf("GetChunkFeedbackScore: %v", err)
	}
	if score != 1.0 {
		t.Errorf("expected summed score 1.0, got %v", score)
	}

	byQuery, err := r.GetFeedbackByQuery(ctx, "q1")
	if err != nil {
		t.Fatalf("GetFeedbackByQuery: %v", err)
	}
	if len(byQuery) != 3 {
		t.Errorf("expected 3 feedback rows for query, got %d", len(byQuery))
	}
}

func TestQueryLogAndMetrics(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	logs := []QueryLog{
		{QueryText: "q1", Route: "kg-rag", Provider: "ollama", InputTokens: 100, OutputTokens: 50, ChunksRetrieved: 10, ChunksSent: 5, LatencyMs: 200},
		{QueryText: "q2", Route: "kg-rag", Provider: "ollama", InputTokens: 200, OutputTokens: 100, ChunksRetrieved: 20, ChunksSent: 10, LatencyMs: 400},
		{QueryText: "q3", Route: "raptor", Provider: "ollama", InputTokens: 300, OutputTokens: 150, ChunksRetrieved: 30, ChunksSent: 15, LatencyMs: 600},
	}
	for i := range logs {
		if err := r.InsertQueryLog(ctx, &logs[i]); err != nil {
			t.Fatalf("InsertQueryLog: %v", err)
		}
	}

	m, err := r.GetQueryMetrics(ctx)
	if err != nil {
		t.Fatalf("GetQueryMetrics: %v", err)
	}
	if m.TotalQueries != 3 {
		t.Errorf("expected 3 total queries, got %d", m.TotalQueries)
	}
	if m.AvgInputTokens != 200 { // (100+200+300)/3
		t.Errorf("expected avg input 200, got %v", m.AvgInputTokens)
	}
	if m.TotalOutputTokens != 300 { // 50+100+150
		t.Errorf("expected total output 300, got %d", m.TotalOutputTokens)
	}
	if m.AvgTotalTokens != 300 { // (150+300+450)/3
		t.Errorf("expected avg total 300, got %v", m.AvgTotalTokens)
	}

	byRoute, err := r.GetQueryMetricsByRoute(ctx)
	if err != nil {
		t.Fatalf("GetQueryMetricsByRoute: %v", err)
	}
	kg, ok := byRoute["kg-rag"]
	if !ok {
		t.Fatal("missing kg-rag metrics")
	}
	if kg.TotalQueries != 2 || kg.AvgInputTokens != 150 { // (100+200)/2
		t.Errorf("kg-rag metrics wrong: %+v", kg)
	}
	raptor, ok := byRoute["raptor"]
	if !ok {
		t.Fatal("missing raptor metrics")
	}
	if raptor.TotalQueries != 1 || raptor.AvgLatencyMs != 600 {
		t.Errorf("raptor metrics wrong: %+v", raptor)
	}
}

func TestDeleteDocumentCascade(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	chunk := &Chunk{DocumentID: docID, Content: "c", TokenCount: 1, Position: 0}
	if err := r.InsertChunk(ctx, chunk); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}
	ent := &Entity{Name: "APT29", EntityType: "THREAT_ACTOR"}
	mustInsertEntity(t, r, ent)
	if err := r.LinkChunkEntity(ctx, chunk.ID, ent.ID); err != nil {
		t.Fatalf("LinkChunkEntity: %v", err)
	}

	if err := r.DeleteDocument(ctx, docID); err != nil {
		t.Fatalf("DeleteDocument: %v", err)
	}

	chunks, err := r.GetChunksByDocument(ctx, docID)
	if err != nil {
		t.Fatalf("GetChunksByDocument: %v", err)
	}
	if len(chunks) != 0 {
		t.Errorf("expected chunks removed by cascade, got %d", len(chunks))
	}

	// chunk_entities link should be gone.
	linkChunks, err := r.GetChunksByEntity(ctx, ent.ID)
	if err != nil {
		t.Fatalf("GetChunksByEntity: %v", err)
	}
	if len(linkChunks) != 0 {
		t.Errorf("expected chunk_entity links removed, got %d", len(linkChunks))
	}

	// Entity itself must survive — it is independent of the document.
	if _, err := r.GetEntity(ctx, ent.ID); err != nil {
		t.Errorf("entity should still exist after document delete: %v", err)
	}
}

func TestBatchInsertPerformance(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()

	entities := make([]Entity, 1000)
	for i := range entities {
		entities[i] = Entity{Name: "Entity", EntityType: "TECHNIQUE"}
	}

	start := time.Now()
	if err := r.InsertEntities(ctx, entities); err != nil {
		t.Fatalf("InsertEntities: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Errorf("batch insert took %v, expected < 1s", elapsed)
	}

	count, err := r.GetEntityCount(ctx, "")
	if err != nil {
		t.Fatalf("GetEntityCount: %v", err)
	}
	if count != 1000 {
		t.Errorf("expected 1000 entities, got %d", count)
	}
}

func TestGetStats(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	docID := insertTestDocument(t, r, "markdown")

	if err := r.InsertChunk(ctx, &Chunk{DocumentID: docID, Content: "c", TokenCount: 1, Position: 0}); err != nil {
		t.Fatalf("InsertChunk: %v", err)
	}

	a := &Entity{Name: "APT29", EntityType: "THREAT_ACTOR"}
	b := &Entity{Name: "T1059", EntityType: "TECHNIQUE"}
	c := &Entity{Name: "T1055", EntityType: "TECHNIQUE"}
	mustInsertEntity(t, r, a)
	mustInsertEntity(t, r, b)
	mustInsertEntity(t, r, c)
	if err := r.InsertRelationship(ctx, &Relationship{SourceID: a.ID, TargetID: b.ID, RelType: "USES"}); err != nil {
		t.Fatalf("InsertRelationship: %v", err)
	}
	if err := r.InsertQueryLog(ctx, &QueryLog{QueryText: "q", Route: "naive", Provider: "ollama"}); err != nil {
		t.Fatalf("InsertQueryLog: %v", err)
	}

	stats, err := r.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Documents != 1 || stats.Chunks != 1 || stats.Entities != 3 || stats.Relationships != 1 || stats.Queries != 1 {
		t.Errorf("unexpected stats: %+v", stats)
	}
	if stats.EntityCounts["TECHNIQUE"] != 2 || stats.EntityCounts["THREAT_ACTOR"] != 1 {
		t.Errorf("unexpected entity counts: %+v", stats.EntityCounts)
	}
}

// mustInsertEntity inserts an entity and fails the test on error.
func mustInsertEntity(t *testing.T, r *Repository, e *Entity) {
	t.Helper()
	if err := r.InsertEntity(context.Background(), e); err != nil {
		t.Fatalf("InsertEntity %q: %v", e.Name, err)
	}
}
