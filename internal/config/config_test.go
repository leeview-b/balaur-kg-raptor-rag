package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeConfig writes content to a temp file and returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	return path
}

const validConfig = `
server:
  port: 8080
database:
  path: balaur.db
llm:
  default: ollama
  providers:
    ollama:
      base_url: http://localhost:11434
      completion_model: gemma3:4b
      embedding_model: nomic-embed-text
    anthropic:
      api_key: ${TEST_ANTHROPIC_KEY}
      completion_model: claude-sonnet-4-6
`

func TestLoad_ValidConfig(t *testing.T) {
	path := writeConfig(t, validConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Errorf("expected port 8080, got %d", cfg.Server.Port)
	}
	if cfg.Database.Path != "balaur.db" {
		t.Errorf("expected database path balaur.db, got %q", cfg.Database.Path)
	}
	if cfg.LLM.Default != "ollama" {
		t.Errorf("expected default ollama, got %q", cfg.LLM.Default)
	}
	ollama, ok := cfg.LLM.Providers["ollama"]
	if !ok {
		t.Fatal("missing ollama provider")
	}
	if ollama.CompletionModel != "gemma3:4b" || ollama.EmbeddingModel != "nomic-embed-text" {
		t.Errorf("unexpected ollama models: %+v", ollama)
	}
}

func TestLoad_EnvSubstitution(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "secret-123")
	path := writeConfig(t, validConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.LLM.Providers["anthropic"].APIKey; got != "secret-123" {
		t.Errorf("expected env-substituted api_key, got %q", got)
	}
}

func TestLoad_EnvSubstitutionMissingVarIsEmpty(t *testing.T) {
	os.Unsetenv("TEST_ANTHROPIC_KEY")
	path := writeConfig(t, validConfig)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.LLM.Providers["anthropic"].APIKey; got != "" {
		t.Errorf("expected empty api_key for unset env var, got %q", got)
	}
}

// TestLoad_EnvSubstitutionEmbedded covers ${VAR} references embedded within a
// larger value (not just whole-value substitution), which os.Expand handles.
func TestLoad_EnvSubstitutionEmbedded(t *testing.T) {
	t.Setenv("TEST_OLLAMA_HOST", "ollama.internal")
	t.Setenv("TEST_OLLAMA_PORT", "12345")
	const cfgText = `
server:
  port: 8080
database:
  path: balaur.db
llm:
  default: ollama
  providers:
    ollama:
      base_url: http://${TEST_OLLAMA_HOST}:${TEST_OLLAMA_PORT}
      completion_model: gemma3:4b
      embedding_model: nomic-embed-text
`
	cfg, err := Load(writeConfig(t, cfgText))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.LLM.Providers["ollama"].BaseURL, "http://ollama.internal:12345"; got != want {
		t.Errorf("base_url = %q, want %q", got, want)
	}
}

func TestLoad_MissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml")); err == nil {
		t.Fatal("expected error for missing config file, got nil")
	}
}

func TestLoad_ValidationErrors(t *testing.T) {
	cases := map[string]string{
		"bad port": `
server: {port: 0}
database: {path: balaur.db}
llm:
  default: ollama
  providers: {ollama: {base_url: x}}
`,
		"empty database path": `
server: {port: 8080}
database: {path: ""}
llm:
  default: ollama
  providers: {ollama: {base_url: x}}
`,
		"empty default": `
server: {port: 8080}
database: {path: balaur.db}
llm:
  default: ""
  providers: {ollama: {base_url: x}}
`,
		"no providers": `
server: {port: 8080}
database: {path: balaur.db}
llm:
  default: ollama
  providers: {}
`,
		"default not in providers": `
server: {port: 8080}
database: {path: balaur.db}
llm:
  default: bedrock
  providers: {ollama: {base_url: x}}
`,
		// The default provider is deep-validated: ollama here is missing both
		// completion_model and embedding_model.
		"default provider missing required fields": `
server: {port: 8080}
database: {path: balaur.db}
llm:
  default: ollama
  providers: {ollama: {base_url: x}}
`,
		// A default anthropic with an unset api_key must fail at startup, not at
		// the first call (finding #6).
		"default anthropic missing api_key": `
server: {port: 8080}
database: {path: balaur.db}
llm:
  default: anthropic
  providers:
    anthropic: {completion_model: claude-sonnet-4-6, api_key: ""}
`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, content)
			if _, err := Load(path); err == nil {
				t.Errorf("expected validation error for %q, got nil", name)
			}
		})
	}
}
