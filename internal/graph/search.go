package graph

import (
	"regexp"
	"sort"
	"strings"
)

// attackIDPattern matches a MITRE ATT&CK technique ID such as "T1566" or
// "T1566.001", used to route ID-shaped queries through metadata matching.
var attackIDPattern = regexp.MustCompile(`^[Tt]\d{4}(\.\d{3})?$`)

// SearchResult represents a search match with relevance info.
type SearchResult struct {
	Node      *Node
	MatchType string  // "exact", "prefix", "contains"
	Score     float64 // 1.0 for exact, 0.8 for prefix, 0.5 for contains
}

// Search finds nodes whose name matches the query, checking exact, prefix, and
// substring matches (all case-insensitive). Queries shaped like an ATT&CK ID
// also match against entity metadata. Results are sorted by score descending
// and limited to maxResults (non-positive means unlimited).
func (g *Graph) Search(query string, maxResults int) []SearchResult {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}

	g.mu.RLock()
	defer g.mu.RUnlock()

	isAttackID := attackIDPattern.MatchString(query)
	lowerQuery := strings.ToLower(query)

	var results []SearchResult
	for _, n := range g.nodes {
		if matchType, score, ok := nameMatch(n.Name, lowerQuery); ok {
			results = append(results, SearchResult{Node: n, MatchType: matchType, Score: score})
			continue
		}
		// For ATT&CK-ID queries, fall back to the metadata JSON, which carries
		// the attack_id even when the name form differs.
		if isAttackID && strings.Contains(strings.ToLower(n.Metadata), lowerQuery) {
			results = append(results, SearchResult{Node: n, MatchType: "contains", Score: 0.5})
		}
	}

	// Sort by score descending, breaking ties by name for stable output.
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		return results[i].Node.Name < results[j].Node.Name
	})

	if maxResults > 0 && len(results) > maxResults {
		results = results[:maxResults]
	}
	return results
}

// nameMatch classifies how name matches an already-lowercased query, returning
// the match type, score, and whether it matched at all.
func nameMatch(name, lowerQuery string) (string, float64, bool) {
	lowerName := strings.ToLower(name)
	switch {
	case lowerName == lowerQuery:
		return "exact", 1.0, true
	case strings.HasPrefix(lowerName, lowerQuery):
		return "prefix", 0.8, true
	case strings.Contains(lowerName, lowerQuery):
		return "contains", 0.5, true
	}
	return "", 0, false
}

// FindEntitiesByName returns nodes whose name matches exactly
// (case-insensitive). Multiple nodes may share a name.
func (g *Graph) FindEntitiesByName(name string) []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var matches []*Node
	for _, n := range g.nodes {
		if strings.EqualFold(n.Name, name) {
			matches = append(matches, n)
		}
	}
	return matches
}

// FindEntitiesByType returns all nodes of the given entity type
// (case-insensitive), sorted by name.
func (g *Graph) FindEntitiesByType(entityType string) []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var matches []*Node
	for _, n := range g.nodes {
		if strings.EqualFold(n.EntityType, entityType) {
			matches = append(matches, n)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Name < matches[j].Name })
	return matches
}
