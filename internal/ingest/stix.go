// Package ingest parses external threat-intelligence formats into balaur's
// storage model. Its first citizen is a STIX 2.1 bundle parser that turns the
// MITRE ATT&CK Enterprise dataset into knowledge-graph entities and
// relationships.
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// stixTypeToEntityType maps a STIX object type to the storage entity_type enum.
// STIX object types absent from this map are unsupported and skipped silently.
var stixTypeToEntityType = map[string]string{
	"intrusion-set":    "THREAT_ACTOR",
	"attack-pattern":   "TECHNIQUE",
	"malware":          "MALWARE",
	"tool":             "TOOL",
	"course-of-action": "MITIGATION",
	"campaign":         "CAMPAIGN",
}

// stixRelToRelType maps a STIX relationship_type to the storage rel_type enum.
// Relationship types absent from this map fall back to RELATES_TO.
var stixRelToRelType = map[string]string{
	"uses":            "USES",
	"mitigates":       "MITIGATES",
	"attributed-to":   "ATTRIBUTED_TO",
	"targets":         "TARGETS",
	"subtechnique-of": "SUBTECHNIQUE_OF",
	"revoked-by":      "REVOKED_BY",
}

// stixStore is the narrow slice of the storage layer the STIX ingester needs,
// defined consumer-side so it depends on these seven methods rather than the
// whole *storage.Repository surface.
type stixStore interface {
	InsertDocument(ctx context.Context, doc *storage.Document) error
	ListEntities(ctx context.Context, entityType string, limit, offset int) ([]storage.Entity, error)
	InsertEntities(ctx context.Context, entities []storage.Entity) error
	GetRelationshipCount(ctx context.Context) (int, error)
	InsertRelationships(ctx context.Context, rels []storage.Relationship) error
	InsertChunks(ctx context.Context, chunks []storage.Chunk) error
	LinkChunkEntities(ctx context.Context, links []storage.ChunkEntity) error
}

// STIXIngester parses a STIX 2.1 bundle and stores entities/relationships.
type STIXIngester struct {
	repo stixStore
}

// NewSTIXIngester constructs a STIXIngester backed by the given repository.
func NewSTIXIngester(repo stixStore) *STIXIngester {
	return &STIXIngester{repo: repo}
}

// IngestResult summarizes what was parsed and stored.
type IngestResult struct {
	DocumentID           string         `json:"document_id"`
	EntitiesParsed       int            `json:"entities_parsed"`
	EntitiesStored       int            `json:"entities_stored"`
	EntitiesSkipped      int            `json:"entities_skipped"` // revoked/deprecated
	RelationshipsParsed  int            `json:"relationships_parsed"`
	RelationshipsStored  int            `json:"relationships_stored"`
	RelationshipsSkipped int            `json:"relationships_skipped"` // dangling refs
	SkippedObjectTypes   map[string]int `json:"skipped_object_types"`  // count by type
}

// stixBundle is the top-level STIX 2.1 envelope. Only the objects array matters.
type stixBundle struct {
	Type    string       `json:"type"`
	ID      string       `json:"id"`
	Objects []stixObject `json:"objects"`
}

// stixObject models only the STIX fields balaur needs — not the full spec.
type stixObject struct {
	Type             string           `json:"type"`
	ID               string           `json:"id"`
	Name             string           `json:"name"`
	Description      string           `json:"description"`
	Aliases          []string         `json:"aliases"`
	Revoked          bool             `json:"revoked"`
	Deprecated       bool             `json:"x_mitre_deprecated"`
	Platforms        []string         `json:"x_mitre_platforms"`
	KillChainPhases  []killChainPhase `json:"kill_chain_phases"`
	ExternalRefs     []externalRef    `json:"external_references"`
	SourceRef        string           `json:"source_ref"`
	TargetRef        string           `json:"target_ref"`
	RelationshipType string           `json:"relationship_type"`
	FirstSeen        string           `json:"first_seen"`
	LastSeen         string           `json:"last_seen"`
}

type killChainPhase struct {
	KillChainName string `json:"kill_chain_name"`
	PhaseName     string `json:"phase_name"`
}

type externalRef struct {
	SourceName string `json:"source_name"`
	ExternalID string `json:"external_id"`
	URL        string `json:"url"`
}

// IngestFile reads a STIX 2.1 JSON file from disk and ingests it, returning a
// summary of what was parsed and stored. Entities are inserted before any
// relationships so foreign keys resolve, and re-ingesting the same file is a
// no-op thanks to the stix_id UNIQUE constraint and edge deduplication.
func (s *STIXIngester) IngestFile(ctx context.Context, path string) (*IngestResult, error) {
	start := time.Now()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading stix file %q: %w", path, err)
	}

	var bundle stixBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return nil, fmt.Errorf("parsing stix bundle %q: %w", path, err)
	}

	result := &IngestResult{SkippedObjectTypes: make(map[string]int)}

	// Store the document record up front so chunks can reference it.
	doc := &storage.Document{Filename: filepath.Base(path), DocType: "stix"}
	if err := s.repo.InsertDocument(ctx, doc); err != nil {
		return nil, fmt.Errorf("storing stix document record: %w", err)
	}
	result.DocumentID = doc.ID

	// stixToInternal maps a STIX ID to the internal entity UUID. It is seeded
	// with entities already in the database so re-ingestion still resolves
	// relationships, then extended with newly inserted entities.
	stixToInternal, err := s.existingStixIDs(ctx)
	if err != nil {
		return nil, err
	}

	// First pass: turn supported, live objects into candidate entities and
	// collect relationship objects for the second pass.
	var newEntities []storage.Entity
	var relObjects []stixObject
	for i := range bundle.Objects {
		obj := &bundle.Objects[i]

		if obj.Type == "relationship" {
			relObjects = append(relObjects, *obj)
			continue
		}

		entityType, supported := stixTypeToEntityType[obj.Type]
		if !supported {
			result.SkippedObjectTypes[obj.Type]++
			continue
		}

		result.EntitiesParsed++
		if obj.Revoked || obj.Deprecated {
			result.EntitiesSkipped++
			continue
		}
		// Already stored (from a prior ingestion): keep the existing mapping so
		// relationships resolve, but do not re-insert.
		//
		// Limitation: re-ingestion skips existing entities entirely (by STIX ID).
		// If MITRE updates an entity's description or aliases in a newer ATT&CK
		// version, those changes will not be reflected. A production system would
		// upsert on stix_id, merging updated fields.
		if _, exists := stixToInternal[obj.ID]; exists {
			continue
		}

		ent := stixObjectToEntity(obj, entityType)
		stixToInternal[obj.ID] = ent.ID
		newEntities = append(newEntities, ent)
	}

	if err := s.repo.InsertEntities(ctx, newEntities); err != nil {
		return nil, fmt.Errorf("storing entities: %w", err)
	}
	result.EntitiesStored = len(newEntities)

	// Second pass: resolve and store relationships.
	relsBefore, err := s.repo.GetRelationshipCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("counting relationships before insert: %w", err)
	}

	var rels []storage.Relationship
	for i := range relObjects {
		obj := &relObjects[i]
		result.RelationshipsParsed++

		sourceID, srcOK := stixToInternal[obj.SourceRef]
		targetID, tgtOK := stixToInternal[obj.TargetRef]
		if !srcOK || !tgtOK {
			// Dangling reference: one endpoint was an unsupported, revoked, or
			// deprecated object we did not ingest.
			result.RelationshipsSkipped++
			slog.Debug("skipping dangling stix relationship",
				"source_ref", obj.SourceRef, "target_ref", obj.TargetRef,
				"relationship_type", obj.RelationshipType)
			continue
		}

		rels = append(rels, storage.Relationship{
			SourceID:    sourceID,
			TargetID:    targetID,
			RelType:     mapRelType(obj.RelationshipType),
			Description: obj.Description,
		})
	}

	if err := s.repo.InsertRelationships(ctx, rels); err != nil {
		return nil, fmt.Errorf("storing relationships: %w", err)
	}

	relsAfter, err := s.repo.GetRelationshipCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("counting relationships after insert: %w", err)
	}
	// Limitation: RelationshipsStored is computed as a before/after DB delta.
	// This is accurate for sequential single-user ingestion but would miscount
	// if two ingestions ran concurrently. Acceptable for this project.
	result.RelationshipsStored = relsAfter - relsBefore

	// Chunk and link the descriptions of the newly stored entities. Embeddings
	// are generated in Phase 4, so Embedding/EmbedDim are left unset.
	if err := s.storeEntityChunks(ctx, doc.ID, newEntities); err != nil {
		return nil, err
	}

	slog.Info("stix ingestion complete",
		"document_id", result.DocumentID,
		"entities_parsed", result.EntitiesParsed,
		"entities_stored", result.EntitiesStored,
		"entities_skipped", result.EntitiesSkipped,
		"relationships_parsed", result.RelationshipsParsed,
		"relationships_stored", result.RelationshipsStored,
		"relationships_skipped", result.RelationshipsSkipped,
		"skipped_object_types", len(result.SkippedObjectTypes),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return result, nil
}

// existingStixIDs builds a STIX ID → internal ID map from the entities already
// in the database, so re-ingestion resolves relationships without duplicating
// entities.
func (s *STIXIngester) existingStixIDs(ctx context.Context) (map[string]string, error) {
	entities, err := s.repo.ListEntities(ctx, "", 0, 0)
	if err != nil {
		return nil, fmt.Errorf("loading existing entities: %w", err)
	}
	m := make(map[string]string, len(entities))
	for _, e := range entities {
		if e.StixID != "" {
			m[e.StixID] = e.ID
		}
	}
	return m, nil
}

// stixObjectToEntity converts a supported STIX object into a storage.Entity,
// assigning the internal UUID up front so relationships can be resolved before
// insertion. For techniques, the ATT&CK ID is prepended to the name.
func stixObjectToEntity(obj *stixObject, entityType string) storage.Entity {
	name := obj.Name
	if entityType == "TECHNIQUE" {
		if attackID := extractAttackID(obj.ExternalRefs); attackID != "" {
			name = attackID + " - " + obj.Name
		}
	}
	return storage.Entity{
		ID:          uuid.New().String(),
		StixID:      obj.ID,
		Name:        name,
		EntityType:  entityType,
		Description: obj.Description,
		Metadata:    buildMetadata(obj),
	}
}

// extractAttackID returns the MITRE ATT&CK external ID (e.g. "T1566.001") from
// a STIX object's external references, or "" if none is present.
func extractAttackID(refs []externalRef) string {
	for _, ref := range refs {
		if ref.SourceName == "mitre-attack" && ref.ExternalID != "" {
			return ref.ExternalID
		}
	}
	return ""
}

// buildMetadata serializes the extra STIX fields worth keeping (aliases,
// platforms, kill-chain phases, ATT&CK ID, campaign dates) to a JSON string.
// Returns "" when there is nothing to store.
func buildMetadata(obj *stixObject) string {
	meta := make(map[string]any)
	if len(obj.Aliases) > 0 {
		meta["aliases"] = obj.Aliases
	}
	if len(obj.Platforms) > 0 {
		meta["platforms"] = obj.Platforms
	}
	if len(obj.KillChainPhases) > 0 {
		phases := make([]string, 0, len(obj.KillChainPhases))
		for _, p := range obj.KillChainPhases {
			phases = append(phases, p.PhaseName)
		}
		meta["kill_chain_phases"] = phases
	}
	if attackID := extractAttackID(obj.ExternalRefs); attackID != "" {
		meta["attack_id"] = attackID
	}
	if obj.FirstSeen != "" {
		meta["first_seen"] = obj.FirstSeen
	}
	if obj.LastSeen != "" {
		meta["last_seen"] = obj.LastSeen
	}
	if len(meta) == 0 {
		return ""
	}
	b, err := json.Marshal(meta)
	if err != nil {
		// The values are plain strings/slices; marshaling cannot realistically
		// fail, but degrade gracefully rather than aborting the whole ingest.
		slog.Warn("marshaling entity metadata", "stix_id", obj.ID, "err", err)
		return ""
	}
	return string(b)
}

// mapRelType maps a STIX relationship_type to a storage rel_type, falling back
// to RELATES_TO for any type outside the supported set.
func mapRelType(stixRelType string) string {
	if rt, ok := stixRelToRelType[stixRelType]; ok {
		return rt
	}
	return "RELATES_TO"
}

// storeEntityChunks creates one chunk per entity with a non-empty description
// and links each chunk back to its source entity.
func (s *STIXIngester) storeEntityChunks(ctx context.Context, documentID string, entities []storage.Entity) error {
	var chunks []storage.Chunk
	var entityIDs []string
	for i := range entities {
		e := &entities[i]
		if e.Description == "" {
			continue
		}
		chunks = append(chunks, storage.Chunk{
			DocumentID:  documentID,
			Content:     e.Description,
			Section:     e.Name,
			TokenCount:  len(strings.Fields(e.Description)),
			Position:    len(chunks),
			RaptorLevel: 0,
		})
		entityIDs = append(entityIDs, e.ID)
	}

	if len(chunks) == 0 {
		return nil
	}

	if err := s.repo.InsertChunks(ctx, chunks); err != nil {
		return fmt.Errorf("storing entity chunks: %w", err)
	}

	links := make([]storage.ChunkEntity, len(chunks))
	for i := range chunks {
		links[i] = storage.ChunkEntity{ChunkID: chunks[i].ID, EntityID: entityIDs[i]}
	}
	if err := s.repo.LinkChunkEntities(ctx, links); err != nil {
		return fmt.Errorf("linking chunks to entities: %w", err)
	}
	return nil
}

// Real-data benchmark (enterprise-attack.json, MITRE ATT&CK Enterprise v19.1):
//   - File size: 50.8 MB
//   - Total STIX objects: 25,843
//   - Entities parsed: 2,195, stored: 1,792, skipped: 403 (revoked/deprecated)
//   - Relationships parsed: 21,025, stored: 20,169, skipped: 856 (dangling)
//   - Chunks created: 1,792 (one per entity description)
//   - Skipped object types: x-mitre-analytic (1,758), x-mitre-detection-strategy
//     (699), x-mitre-data-component (109), x-mitre-data-source (38),
//     x-mitre-tactic (15), plus one each of x-mitre-matrix, x-mitre-collection,
//     identity, marking-definition
//   - Entity type breakdown: MALWARE 726, TECHNIQUE 697, THREAT_ACTOR 174,
//     TOOL 95, CAMPAIGN 56, MITIGATION 44
//   - Ingestion time: ~0.69s end-to-end (HTTP round-trip incl. graph reload;
//     read + parse + batch insert dominate)
//   - Graph load time (LoadFromDB): ~54 ms — well under the 1s target
//   - Graph: 1,792 nodes, 20,169 edges
//   - Memory (graph in-memory): ~5–10 MB estimated (~1.5 MB entity descriptions
//     + ~1.8 MB edge structs + node/edge map and pointer overhead)
