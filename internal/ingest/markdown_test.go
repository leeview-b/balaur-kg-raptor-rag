package ingest

import (
	"fmt"
	"strings"
	"testing"
)

// wordPara builds a paragraph of n space-separated words.
func wordPara(n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = "word"
	}
	return strings.Join(words, " ")
}

// findChunkContaining returns the first chunk whose content contains sub, or
// nil if none does.
func findChunkContaining(chunks []ChunkResult, sub string) *ChunkResult {
	for i := range chunks {
		if strings.Contains(chunks[i].Content, sub) {
			return &chunks[i]
		}
	}
	return nil
}

func TestChunkText_BasicSections(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	text := fmt.Sprintf("## Alpha\n\n%s\n\n## Beta\n\n%s\n\n## Gamma\n\n%s\n",
		wordPara(200), wordPara(200), wordPara(200))

	chunks := c.ChunkText(text, "doc")
	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	want := []string{"Alpha", "Beta", "Gamma"}
	for i, ch := range chunks {
		if ch.Position != i {
			t.Errorf("chunk %d: position = %d, want %d", i, ch.Position, i)
		}
		if ch.Section != want[i] {
			t.Errorf("chunk %d: section = %q, want %q", i, ch.Section, want[i])
		}
		if ch.TokenCount == 0 {
			t.Errorf("chunk %d: token count is zero", i)
		}
	}
}

func TestChunkText_LongSection(t *testing.T) {
	c := NewMarkdownChunker(500, 2)

	var sb strings.Builder
	sb.WriteString("## Operation\n\n")
	for i := 0; i < 100; i++ {
		sb.WriteString(fmt.Sprintf(
			"Sentence number %d describes how the adversary moved laterally through the network using stolen credentials",
			i))
		sb.WriteString(". ")
	}
	sb.WriteString("\n")

	chunks := c.ChunkText(sb.String(), "doc")
	if len(chunks) < 3 || len(chunks) > 4 {
		t.Fatalf("expected 3-4 chunks, got %d", len(chunks))
	}

	// Every chunk should be under this section.
	for i, ch := range chunks {
		if ch.Section != "Operation" {
			t.Errorf("chunk %d: section = %q, want Operation", i, ch.Section)
		}
	}

	// The last 2 sentences of chunk N must appear at the start of chunk N+1.
	for i := 0; i < len(chunks)-1; i++ {
		sents := splitSentences(chunks[i].Content)
		if len(sents) < 2 {
			t.Fatalf("chunk %d has fewer than 2 sentences", i)
		}
		overlap := strings.Join(sents[len(sents)-2:], " ")
		if !strings.HasPrefix(chunks[i+1].Content, overlap) {
			t.Errorf("chunk %d does not begin with the last 2 sentences of chunk %d\noverlap=%q\nnext=%q",
				i+1, i, overlap, chunks[i+1].Content[:min(len(chunks[i+1].Content), len(overlap)+20)])
		}
	}
}

func TestChunkText_EmptyInput(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	chunks := c.ChunkText("   \n\n  ", "doc")
	if len(chunks) != 0 {
		t.Fatalf("expected 0 chunks for empty input, got %d", len(chunks))
	}
}

func TestChunkText_NoHeadings(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	text := wordPara(120) + "\n\n" + wordPara(120)

	chunks := c.ChunkText(text, "report-name")
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk")
	}
	for i, ch := range chunks {
		if ch.Section != "report-name" {
			t.Errorf("chunk %d: section = %q, want fallback report-name", i, ch.Section)
		}
	}
}

func TestChunkText_PreservesTableIntegrity(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	text := "## Techniques\n\nThe following techniques were observed.\n\n" +
		"| Technique | Description |\n" +
		"| --- | --- |\n" +
		"| T1566 | Phishing |\n" +
		"| T1059 | Command and scripting interpreter |\n"

	chunks := c.ChunkText(text, "doc")
	ch := findChunkContaining(chunks, "T1566")
	if ch == nil {
		t.Fatal("no chunk contains the first table row")
	}
	if !strings.Contains(ch.Content, "T1059") {
		t.Error("table was split: first and last rows landed in different chunks")
	}
}

func TestChunkText_PreservesCodeBlocks(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	// The fenced code block contains a blank line to prove blank lines inside a
	// code block do not split it.
	text := "## Example\n\nRun the following:\n\n" +
		"```\nline1\nline2\n\nline3\n```\n\nThat completes the example.\n"

	chunks := c.ChunkText(text, "doc")
	ch := findChunkContaining(chunks, "line1")
	if ch == nil {
		t.Fatal("no chunk contains the code block start")
	}
	if !strings.Contains(ch.Content, "line3") {
		t.Error("code block was split across chunks")
	}
}

func TestChunkText_MergesShortSections(t *testing.T) {
	c := NewMarkdownChunker(500, 2)
	var sb strings.Builder
	for i := 0; i < 5; i++ {
		sb.WriteString(fmt.Sprintf("## Section %d\n\nA very short note here.\n\n", i))
	}

	chunks := c.ChunkText(sb.String(), "doc")
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk")
	}
	if len(chunks) >= 5 {
		t.Errorf("expected short sections to merge into fewer than 5 chunks, got %d", len(chunks))
	}
}
