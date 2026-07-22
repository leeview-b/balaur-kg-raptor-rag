// Package config loads balaur's YAML configuration and resolves environment
// variable references for sensitive values.
package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config is the top-level application configuration.
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	LLM      LLMConfig      `yaml:"llm"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port int `yaml:"port"`
	// APIKey, when non-empty, is the static bearer token required on every
	// endpoint except the health probe. Empty (the default) runs the server
	// open, which is only appropriate on localhost. Supports ${ENV_VAR}.
	APIKey string `yaml:"api_key"`
	// EnableDebugEndpoints registers the /api/test/* LLM-passthrough endpoints.
	// They run arbitrary prompts through the configured provider (a cost and DoS
	// surface), so they default to off and should stay off on any exposed build.
	EnableDebugEndpoints bool `yaml:"enable_debug_endpoints"`
}

// DatabaseConfig holds settings for the SQLite storage layer.
type DatabaseConfig struct {
	Path string `yaml:"path"`
}

// LLMConfig describes the available LLM providers and which one is used by default.
type LLMConfig struct {
	Default   string                    `yaml:"default"`
	Providers map[string]ProviderConfig `yaml:"providers"`
}

// ProviderConfig holds the connection and model settings for a single LLM
// provider. The timeout fields are optional; a zero or omitted value lets the
// provider fall back to its built-in default (see llm.NewOllamaProvider).
type ProviderConfig struct {
	BaseURL                  string `yaml:"base_url"`
	Region                   string `yaml:"region"`
	APIKey                   string `yaml:"api_key"`
	CompletionModel          string `yaml:"completion_model"`
	EmbeddingModel           string `yaml:"embedding_model"`
	CompletionTimeoutSeconds int    `yaml:"completion_timeout_seconds"`
	EmbeddingTimeoutSeconds  int    `yaml:"embedding_timeout_seconds"`
}

// Load reads the YAML configuration at path, resolving any ${ENV_VAR}
// references against the process environment.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file %q: %w", path, err)
	}

	resolveEnv(&cfg)

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validating config file %q: %w", path, err)
	}

	return &cfg, nil
}

// validate performs lightweight sanity checks so a malformed config fails fast
// at startup with a clear message, rather than surfacing as an obscure runtime
// error later.
func (c *Config) validate() error {
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}
	if c.Database.Path == "" {
		return fmt.Errorf("database.path must not be empty")
	}
	if c.LLM.Default == "" {
		return fmt.Errorf("llm.default must name a provider")
	}
	if len(c.LLM.Providers) == 0 {
		return fmt.Errorf("llm.providers must define at least one provider")
	}
	if _, ok := c.LLM.Providers[c.LLM.Default]; !ok {
		return fmt.Errorf("llm.default %q has no matching entry in llm.providers", c.LLM.Default)
	}
	// Deep-validate only the default provider — the one that will actually be
	// registered and used. A non-default entry with an unset ${SECRET} is
	// harmless until selected, so validating all of them would wrongly reject a
	// dev whose config lists (but does not use) a cloud provider.
	if err := validateProvider(c.LLM.Default, c.LLM.Providers[c.LLM.Default]); err != nil {
		return err
	}
	return nil
}

// validateProvider checks that a provider entry carries the connection fields
// its backend needs, so a misconfiguration (e.g. an unset ${ANTHROPIC_API_KEY}
// resolving to "") fails fast at startup rather than at the first LLM call.
func validateProvider(name string, p ProviderConfig) error {
	switch name {
	case "ollama":
		if p.BaseURL == "" {
			return fmt.Errorf("provider %q: base_url must not be empty", name)
		}
		if p.EmbeddingModel == "" {
			return fmt.Errorf("provider %q: embedding_model must not be empty", name)
		}
	case "anthropic":
		if p.APIKey == "" {
			return fmt.Errorf("provider %q: api_key must not be empty (is the referenced env var set?)", name)
		}
	case "bedrock":
		if p.Region == "" {
			return fmt.Errorf("provider %q: region must not be empty", name)
		}
	}
	if p.CompletionModel == "" {
		return fmt.Errorf("provider %q: completion_model must not be empty", name)
	}
	return nil
}

// resolveEnv walks configuration values and replaces any ${ENV_VAR} reference
// with the corresponding environment variable value.
func resolveEnv(cfg *Config) {
	cfg.Server.APIKey = expandEnv(cfg.Server.APIKey)
	for name, provider := range cfg.LLM.Providers {
		provider.BaseURL = expandEnv(provider.BaseURL)
		provider.Region = expandEnv(provider.Region)
		provider.APIKey = expandEnv(provider.APIKey)
		provider.CompletionModel = expandEnv(provider.CompletionModel)
		provider.EmbeddingModel = expandEnv(provider.EmbeddingModel)
		cfg.LLM.Providers[name] = provider
	}
}

// expandEnv resolves ${VAR} (and $VAR) references from the environment,
// including those embedded within a larger string (e.g. "https://${HOST}:${PORT}").
// Unset variables expand to the empty string. This replaces an earlier
// whole-value-only implementation that ignored embedded references.
func expandEnv(value string) string {
	return os.Expand(value, os.Getenv)
}
