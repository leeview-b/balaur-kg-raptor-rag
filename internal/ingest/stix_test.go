package ingest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// newTestRepo creates a fresh in-memory database and repository for a test.
func newTestRepo(t *testing.T) *storage.Repository {
	t.Helper()
	db, err := storage.NewDB(":memory:")
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return storage.NewRepository(db)
}

// sampleBundle is a small, self-consistent STIX 2.1 bundle covering every code
// path: supported and unsupported types, revoked and deprecated objects, and a
// dangling relationship. Expected outcome:
//   - 7 supported objects parsed, 2 skipped (revoked/deprecated), 5 stored
//   - 3 relationships parsed, 1 dangling (skipped), 2 stored
const sampleBundle = `{
  "type": "bundle",
  "id": "bundle--test",
  "objects": [
    {
      "type": "intrusion-set",
      "id": "intrusion-set--apt29",
      "name": "APT29",
      "description": "APT29 is a threat group attributed to Russia.",
      "aliases": ["YTTRIUM", "The Dukes"]
    },
    {
      "type": "intrusion-set",
      "id": "intrusion-set--old",
      "name": "OldGroup",
      "description": "A revoked group.",
      "revoked": true
    },
    {
      "type": "attack-pattern",
      "id": "attack-pattern--spearphish",
      "name": "Spearphishing Attachment",
      "description": "Adversaries may send spearphishing emails with an attachment.",
      "x_mitre_platforms": ["Windows", "macOS", "Linux"],
      "kill_chain_phases": [
        {"kill_chain_name": "mitre-attack", "phase_name": "initial-access"}
      ],
      "external_references": [
        {"source_name": "mitre-attack", "external_id": "T1566.001"}
      ]
    },
    {
      "type": "attack-pattern",
      "id": "attack-pattern--cmdline",
      "name": "Command and Scripting Interpreter",
      "description": "Adversaries may abuse command interpreters.",
      "external_references": [
        {"source_name": "mitre-attack", "external_id": "T1059"}
      ]
    },
    {
      "type": "attack-pattern",
      "id": "attack-pattern--deprecated",
      "name": "Deprecated Technique",
      "description": "This technique is deprecated.",
      "x_mitre_deprecated": true,
      "external_references": [
        {"source_name": "mitre-attack", "external_id": "T9999"}
      ]
    },
    {
      "type": "malware",
      "id": "malware--cobaltstrike",
      "name": "Cobalt Strike",
      "description": "Cobalt Strike is a commercial adversary simulation tool.",
      "x_mitre_platforms": ["Windows"]
    },
    {
      "type": "course-of-action",
      "id": "course-of-action--training",
      "name": "User Training",
      "description": "Train users to identify social engineering."
    },
    {
      "type": "identity",
      "id": "identity--mitre",
      "name": "The MITRE Corporation"
    },
    {
      "type": "marking-definition",
      "id": "marking-definition--tlp"
    },
    {
      "type": "relationship",
      "id": "relationship--uses1",
      "source_ref": "intrusion-set--apt29",
      "target_ref": "attack-pattern--spearphish",
      "relationship_type": "uses"
    },
    {
      "type": "relationship",
      "id": "relationship--mitigates1",
      "source_ref": "course-of-action--training",
      "target_ref": "attack-pattern--spearphish",
      "relationship_type": "mitigates"
    },
    {
      "type": "relationship",
      "id": "relationship--dangling",
      "source_ref": "intrusion-set--apt29",
      "target_ref": "intrusion-set--old",
      "relationship_type": "uses"
    }
  ]
}`

// writeBundle writes content to a temp file and returns its path.
func writeBundle(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bundle.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing bundle: %v", err)
	}
	return path
}

func TestSTIXIngestion(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	ing := NewSTIXIngester(repo)

	res, err := ing.IngestFile(ctx, writeBundle(t, sampleBundle))
	if err != nil {
		t.Fatalf("IngestFile: %v", err)
	}

	// Parse/store/skip counts.
	if res.EntitiesParsed != 7 {
		t.Errorf("EntitiesParsed = %d, want 7", res.EntitiesParsed)
	}
	if res.EntitiesStored != 5 {
		t.Errorf("EntitiesStored = %d, want 5", res.EntitiesStored)
	}
	if res.EntitiesSkipped != 2 {
		t.Errorf("EntitiesSkipped = %d, want 2", res.EntitiesSkipped)
	}
	if res.RelationshipsParsed != 3 {
		t.Errorf("RelationshipsParsed = %d, want 3", res.RelationshipsParsed)
	}
	if res.RelationshipsStored != 2 {
		t.Errorf("RelationshipsStored = %d, want 2", res.RelationshipsStored)
	}
	if res.RelationshipsSkipped != 1 {
		t.Errorf("RelationshipsSkipped = %d, want 1", res.RelationshipsSkipped)
	}

	// Unsupported types recorded.
	if res.SkippedObjectTypes["identity"] != 1 || res.SkippedObjectTypes["marking-definition"] != 1 {
		t.Errorf("SkippedObjectTypes = %v, want identity:1 marking-definition:1", res.SkippedObjectTypes)
	}

	// entity_type distribution.
	stats, err := repo.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	wantCounts := map[string]int{"THREAT_ACTOR": 1, "TECHNIQUE": 2, "MALWARE": 1, "MITIGATION": 1}
	for typ, want := range wantCounts {
		if stats.EntityCounts[typ] != want {
			t.Errorf("entity_type %s count = %d, want %d", typ, stats.EntityCounts[typ], want)
		}
	}
	if stats.Entities != 5 {
		t.Errorf("total entities = %d, want 5", stats.Entities)
	}

	// ATT&CK ID prepended to technique name.
	tech, err := repo.GetEntityByStixID(ctx, "attack-pattern--spearphish")
	if err != nil {
		t.Fatalf("GetEntityByStixID(spearphish): %v", err)
	}
	if tech.Name != "T1566.001 - Spearphishing Attachment" {
		t.Errorf("technique name = %q, want prepended ATT&CK ID", tech.Name)
	}

	// Metadata JSON contains the expected fields.
	var meta map[string]any
	if err := json.Unmarshal([]byte(tech.Metadata), &meta); err != nil {
		t.Fatalf("unmarshaling technique metadata %q: %v", tech.Metadata, err)
	}
	if meta["attack_id"] != "T1566.001" {
		t.Errorf("metadata attack_id = %v, want T1566.001", meta["attack_id"])
	}
	if _, ok := meta["platforms"]; !ok {
		t.Error("metadata missing platforms")
	}
	if _, ok := meta["kill_chain_phases"]; !ok {
		t.Error("metadata missing kill_chain_phases")
	}

	actor, err := repo.GetEntityByStixID(ctx, "intrusion-set--apt29")
	if err != nil {
		t.Fatalf("GetEntityByStixID(apt29): %v", err)
	}
	if !strings.Contains(actor.Metadata, "YTTRIUM") {
		t.Errorf("actor metadata missing aliases: %q", actor.Metadata)
	}

	// rel_type mapping: uses→USES, mitigates→MITIGATES.
	rels, err := repo.GetRelationshipsByEntity(ctx, tech.ID)
	if err != nil {
		t.Fatalf("GetRelationshipsByEntity(tech): %v", err)
	}
	gotRelTypes := map[string]bool{}
	for _, r := range rels {
		gotRelTypes[r.RelType] = true
	}
	if !gotRelTypes["USES"] || !gotRelTypes["MITIGATES"] {
		t.Errorf("technique rel types = %v, want USES and MITIGATES", gotRelTypes)
	}

	// Chunks created for entities with descriptions (all 5 have one).
	if stats.Chunks != 5 {
		t.Errorf("chunks = %d, want 5", stats.Chunks)
	}

	// Chunk-entity links created: the technique's chunk maps back to it.
	techChunks, err := repo.GetChunksByEntity(ctx, tech.ID)
	if err != nil {
		t.Fatalf("GetChunksByEntity(tech): %v", err)
	}
	if len(techChunks) != 1 {
		t.Fatalf("technique chunks = %d, want 1", len(techChunks))
	}
	if techChunks[0].Content != tech.Description {
		t.Errorf("chunk content = %q, want description %q", techChunks[0].Content, tech.Description)
	}

	// Document record created with doc_type "stix".
	doc, err := repo.GetDocument(ctx, res.DocumentID)
	if err != nil {
		t.Fatalf("GetDocument: %v", err)
	}
	if doc.DocType != "stix" {
		t.Errorf("document doc_type = %q, want stix", doc.DocType)
	}
}

func TestSTIXIngestion_EmptyBundle(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	ing := NewSTIXIngester(repo)

	empty := `{
  "type": "bundle",
  "id": "bundle--empty",
  "objects": [
    {"type": "identity", "id": "identity--x", "name": "X"},
    {"type": "marking-definition", "id": "marking-definition--y"}
  ]
}`

	res, err := ing.IngestFile(ctx, writeBundle(t, empty))
	if err != nil {
		t.Fatalf("IngestFile: %v", err)
	}
	if res.EntitiesParsed != 0 || res.EntitiesStored != 0 || res.RelationshipsParsed != 0 {
		t.Errorf("expected all-zero counts, got %+v", res)
	}

	stats, err := repo.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Entities != 0 || stats.Relationships != 0 {
		t.Errorf("expected empty graph, got %d entities, %d relationships", stats.Entities, stats.Relationships)
	}
}

func TestSTIXIngestion_DuplicateIngestion(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	ing := NewSTIXIngester(repo)
	path := writeBundle(t, sampleBundle)

	first, err := ing.IngestFile(ctx, path)
	if err != nil {
		t.Fatalf("first IngestFile: %v", err)
	}
	if first.EntitiesStored != 5 || first.RelationshipsStored != 2 {
		t.Fatalf("first ingest wrong: stored %d entities, %d relationships",
			first.EntitiesStored, first.RelationshipsStored)
	}

	second, err := ing.IngestFile(ctx, path)
	if err != nil {
		t.Fatalf("second IngestFile: %v", err)
	}
	// Entities are deduplicated by the stix_id UNIQUE constraint...
	if second.EntitiesStored != 0 {
		t.Errorf("second ingest EntitiesStored = %d, want 0", second.EntitiesStored)
	}
	// ...and relationships by the (source, target, rel_type) UNIQUE constraint.
	if second.RelationshipsStored != 0 {
		t.Errorf("second ingest RelationshipsStored = %d, want 0", second.RelationshipsStored)
	}

	stats, err := repo.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Entities != 5 {
		t.Errorf("entities after double ingest = %d, want 5", stats.Entities)
	}
	if stats.Relationships != 2 {
		t.Errorf("relationships after double ingest = %d, want 2", stats.Relationships)
	}
}
