package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// shortSectionThreshold is the token count below which a section is considered
// too small to stand alone and is merged forward into the next section.
const shortSectionThreshold = 50

// MarkdownChunker splits adversary-emulation Markdown reports into semantic
// chunks. It splits on heading boundaries first, then packs paragraphs and
// atomic blocks (tables, fenced code) into chunks that target a maximum token
// budget, overlapping adjacent chunks by whole sentences for coherence.
type MarkdownChunker struct {
	maxTokens int // target max tokens per chunk (default 500)
	overlap   int // overlap in whole sentences between adjacent chunks (default 2 sentences)
}

// NewMarkdownChunker constructs a MarkdownChunker. A non-positive maxTokens
// falls back to 500; a negative overlapSentences falls back to 2 (zero is a
// valid, explicit "no overlap").
func NewMarkdownChunker(maxTokens, overlapSentences int) *MarkdownChunker {
	if maxTokens <= 0 {
		maxTokens = 500
	}
	if overlapSentences < 0 {
		overlapSentences = 2
	}
	return &MarkdownChunker{maxTokens: maxTokens, overlap: overlapSentences}
}

// ChunkResult is a single chunk produced by the chunker.
type ChunkResult struct {
	Content    string // chunk text
	Section    string // the heading this chunk falls under
	Position   int    // sequential index within the document
	TokenCount int    // approximate token count (word count as proxy)
}

// ChunkFile reads a Markdown file and splits it into chunks. When the file has
// no headings, the filename (without extension) is used as the fallback section.
func (c *MarkdownChunker) ChunkFile(path string) ([]ChunkResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading markdown file %q: %w", path, err)
	}
	base := filepath.Base(path)
	fallback := strings.TrimSuffix(base, filepath.Ext(base))
	return c.ChunkText(string(raw), fallback), nil
}

// ChunkText splits Markdown text into chunks. fallbackSection names any content
// that precedes the first heading (or the whole document when it has no
// headings). An empty or whitespace-only document yields no chunks.
func (c *MarkdownChunker) ChunkText(text, fallbackSection string) []ChunkResult {
	if strings.TrimSpace(text) == "" {
		return nil
	}

	sections := parseSections(text, fallbackSection)

	// Materialize each section's blocks, dropping sections that carry no content.
	type builtSection struct {
		heading string
		blocks  []string
	}
	var built []builtSection
	for _, s := range sections {
		blocks := splitBlocks(s.bodyLines)
		if len(blocks) == 0 {
			continue
		}
		built = append(built, builtSection{heading: s.heading, blocks: blocks})
	}

	// Merge sections under shortSectionThreshold tokens forward into the next
	// section so tiny headings don't each spawn their own micro-chunk.
	var merged []builtSection
	var carry []string
	carryHeading := ""
	for i := range built {
		heading := built[i].heading
		blocks := built[i].blocks
		if len(carry) > 0 {
			blocks = append(carry, blocks...)
			heading = carryHeading // keep the earliest heading of the merged run
		}
		isLast := i == len(built)-1
		if totalBlockTokens(blocks) < shortSectionThreshold && !isLast {
			carry = blocks
			carryHeading = heading
			continue
		}
		merged = append(merged, builtSection{heading: heading, blocks: blocks})
		carry = nil
		carryHeading = ""
	}
	if len(carry) > 0 {
		merged = append(merged, builtSection{heading: carryHeading, blocks: carry})
	}

	var out []ChunkResult
	pos := 0
	for _, m := range merged {
		var cs []ChunkResult
		cs, pos = c.chunkSection(m.heading, m.blocks, pos)
		out = append(out, cs...)
	}
	return out
}

// rawSection is a heading plus the raw body lines beneath it, before block
// splitting.
type rawSection struct {
	heading   string
	bodyLines []string
}

// parseSections splits the document into sections on heading boundaries. Content
// before the first heading (or an entire heading-less document) is assigned the
// fallback section name. Heading lines inside fenced code blocks are ignored.
func parseSections(text, fallbackSection string) []rawSection {
	lines := strings.Split(text, "\n")
	var sections []rawSection
	heading := fallbackSection
	var body []string
	inCode := false

	flush := func() {
		if hasContent(body) {
			sections = append(sections, rawSection{heading: heading, bodyLines: body})
		}
		body = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			body = append(body, line)
			continue
		}
		if !inCode && isHeading(trimmed) {
			flush()
			heading = headingText(trimmed)
			continue
		}
		body = append(body, line)
	}
	flush()
	return sections
}

// splitBlocks groups a section's body lines into blocks separated by blank
// lines. Fenced code blocks (between ``` markers) and Markdown tables (runs of
// lines starting with "|") are kept intact as single blocks so they are never
// split mid-structure.
func splitBlocks(lines []string) []string {
	var blocks []string
	var cur []string
	inCode := false

	flush := func() {
		if len(cur) > 0 {
			blocks = append(blocks, strings.Join(cur, "\n"))
			cur = nil
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if inCode {
				cur = append(cur, line)
				inCode = false
				flush()
			} else {
				flush() // close any pending paragraph before the code block
				cur = append(cur, line)
				inCode = true
			}
			continue
		}
		if inCode {
			cur = append(cur, line)
			continue
		}
		if trimmed == "" {
			flush()
			continue
		}
		cur = append(cur, line)
	}
	flush()
	return blocks
}

// chunkSection packs a section's blocks into chunks that target maxTokens,
// carrying overlap sentences from each finalized chunk into the next. pos is the
// running document-wide position; the updated position is returned.
func (c *MarkdownChunker) chunkSection(heading string, blocks []string, pos int) ([]ChunkResult, int) {
	units := c.expandBlocks(blocks)

	var out []ChunkResult
	var cur []string
	curTokens := 0
	var overlap []string // trailing sentences carried into the next chunk

	overlapTokens := func() int {
		if len(overlap) == 0 {
			return 0
		}
		return len(strings.Fields(strings.Join(overlap, " ")))
	}

	emit := func() {
		if len(cur) == 0 {
			return
		}
		var b strings.Builder
		if len(overlap) > 0 {
			b.WriteString(strings.Join(overlap, " "))
			b.WriteString("\n\n")
		}
		b.WriteString(strings.Join(cur, "\n\n"))
		content := b.String()
		out = append(out, ChunkResult{
			Content:    content,
			Section:    heading,
			Position:   pos,
			TokenCount: len(strings.Fields(content)),
		})
		pos++

		// Seed the next chunk's overlap with the last c.overlap sentences.
		if c.overlap > 0 {
			sents := splitSentences(content)
			if len(sents) > c.overlap {
				overlap = sents[len(sents)-c.overlap:]
			} else {
				overlap = sents
			}
		} else {
			overlap = nil
		}
		cur = nil
	}

	for _, u := range units {
		ut := len(strings.Fields(u))
		if len(cur) > 0 && curTokens+ut > c.maxTokens {
			emit()
			curTokens = overlapTokens()
		}
		cur = append(cur, u)
		curTokens += ut
	}
	emit()
	return out, pos
}

// expandBlocks splits any non-atomic block that exceeds maxTokens into
// sentences, so no packing unit (other than an unsplittable table or code
// block) is larger than the chunk budget.
func (c *MarkdownChunker) expandBlocks(blocks []string) []string {
	var units []string
	for _, b := range blocks {
		if isAtomic(b) || len(strings.Fields(b)) <= c.maxTokens {
			units = append(units, b)
			continue
		}
		sents := splitSentences(b)
		if len(sents) == 0 {
			units = append(units, b)
			continue
		}
		units = append(units, sents...)
	}
	return units
}

// splitSentences breaks text into sentences, splitting on ". " followed by an
// uppercase letter and on newlines. Trailing punctuation is preserved.
func splitSentences(text string) []string {
	runes := []rune(text)
	var sentences []string
	var b strings.Builder

	appendSentence := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			sentences = append(sentences, s)
		}
		b.Reset()
	}

	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		if ch == '\n' {
			appendSentence()
			continue
		}
		b.WriteRune(ch)
		if ch == '.' && i+2 < len(runes) && runes[i+1] == ' ' && unicode.IsUpper(runes[i+2]) {
			appendSentence()
			i++ // consume the separating space
		}
	}
	appendSentence()
	return sentences
}

// isAtomic reports whether a block must never be split: fenced code blocks and
// Markdown tables.
func isAtomic(block string) bool {
	t := strings.TrimSpace(block)
	return strings.HasPrefix(t, "```") || strings.HasPrefix(t, "|")
}

// isHeading reports whether a trimmed line is an ATX Markdown heading (one or
// more leading '#' followed by a space and text).
func isHeading(trimmed string) bool {
	i := 0
	for i < len(trimmed) && trimmed[i] == '#' {
		i++
	}
	return i > 0 && i < len(trimmed) && trimmed[i] == ' '
}

// headingText returns the heading's text with leading '#' and surrounding
// whitespace stripped.
func headingText(trimmed string) string {
	return strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
}

// hasContent reports whether any line in the slice has non-whitespace content.
func hasContent(lines []string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return true
		}
	}
	return false
}

// totalBlockTokens sums the word-count token proxy across blocks.
func totalBlockTokens(blocks []string) int {
	total := 0
	for _, b := range blocks {
		total += len(strings.Fields(b))
	}
	return total
}

// MarkdownIngester runs the full Markdown pipeline: chunk a report, store the
// chunks, embed every unembedded chunk in the corpus, and build a RAPTOR tree
// for the document.
//
// NOT safe for overlapping ingests: the corpus-wide embedding step (see
// EmbedAllUnembedded) selects globally (WHERE embedding IS NULL), so two ingests
// in flight at once would both grab the same unembedded set and double-embed /
// double-write. Callers must serialize ingestion — the HTTP handler does so with
// a single-flight lock. This mirrors the sequential-ingestion assumption behind
// stix.go's RelationshipsStored delta.
type MarkdownIngester struct {
	repo     markdownStore
	chunker  *MarkdownChunker
	embedder *Embedder
	raptor   *RAPTORBuilder
}

// markdownStore is the narrow slice of the storage layer the ingester itself
// needs; the embedder and RAPTOR builder carry their own storage dependencies.
type markdownStore interface {
	InsertDocument(ctx context.Context, doc *storage.Document) error
	InsertChunks(ctx context.Context, chunks []storage.Chunk) error
}

// NewMarkdownIngester wires the pipeline stages together.
func NewMarkdownIngester(repo markdownStore, chunker *MarkdownChunker, embedder *Embedder, raptor *RAPTORBuilder) *MarkdownIngester {
	return &MarkdownIngester{repo: repo, chunker: chunker, embedder: embedder, raptor: raptor}
}

// MarkdownIngestResult summarizes a full Markdown ingestion.
type MarkdownIngestResult struct {
	DocumentID    string        `json:"document_id"`
	Filename      string        `json:"filename"`
	ChunksCreated int           `json:"chunks_created"`
	Embed         *EmbedResult  `json:"embed"`
	Raptor        *RAPTORResult `json:"raptor"`
	DurationMs    int64         `json:"duration_ms"`
}

// IngestFile runs the full pipeline: chunk → store → embed ALL unembedded →
// build RAPTOR tree. The embedding step also picks up any Phase 3 entity chunks
// that still lack embeddings, so the first run can take several minutes.
func (m *MarkdownIngester) IngestFile(ctx context.Context, path string) (*MarkdownIngestResult, error) {
	start := time.Now()

	chunkResults, err := m.chunker.ChunkFile(path)
	if err != nil {
		return nil, fmt.Errorf("chunking markdown file %q: %w", path, err)
	}

	filename := filepath.Base(path)
	doc := &storage.Document{Filename: filename, DocType: "markdown"}
	if err := m.repo.InsertDocument(ctx, doc); err != nil {
		return nil, fmt.Errorf("storing markdown document record: %w", err)
	}

	chunks := make([]storage.Chunk, len(chunkResults))
	for i, cr := range chunkResults {
		chunks[i] = storage.Chunk{
			DocumentID:  doc.ID,
			Content:     cr.Content,
			Section:     cr.Section,
			TokenCount:  cr.TokenCount,
			Position:    cr.Position,
			RaptorLevel: 0,
		}
	}
	if err := m.repo.InsertChunks(ctx, chunks); err != nil {
		return nil, fmt.Errorf("storing markdown chunks: %w", err)
	}

	slog.Info("markdown chunked and stored",
		"document_id", doc.ID, "filename", filename, "chunks", len(chunks))

	// Embed every unembedded chunk (new Markdown chunks plus any leftover Phase 3
	// entity chunks) so the RAPTOR builder can cluster on their vectors.
	embedResult, err := m.embedder.EmbedAllUnembedded(ctx)
	if err != nil {
		return nil, fmt.Errorf("embedding chunks: %w", err)
	}

	// Build this document's RAPTOR tree, then embed the level-1 summaries it
	// created. BuildTree deliberately does not embed them itself; embedding the
	// explicit returned set keeps that step off the global unembedded-scan path.
	raptorResult, summaryChunks, err := m.raptor.BuildTree(ctx, doc.ID)
	if err != nil {
		return nil, fmt.Errorf("building raptor tree: %w", err)
	}
	if _, err := m.embedder.EmbedChunks(ctx, summaryChunks); err != nil {
		return nil, fmt.Errorf("embedding raptor summaries: %w", err)
	}

	result := &MarkdownIngestResult{
		DocumentID:    doc.ID,
		Filename:      filename,
		ChunksCreated: len(chunks),
		Embed:         embedResult,
		Raptor:        raptorResult,
		DurationMs:    time.Since(start).Milliseconds(),
	}
	slog.Info("markdown ingestion complete",
		"document_id", doc.ID, "filename", filename,
		"chunks_created", result.ChunksCreated,
		"duration_ms", result.DurationMs)
	return result, nil
}
