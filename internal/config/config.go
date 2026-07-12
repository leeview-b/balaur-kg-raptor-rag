// Package config loads balaur's YAML configuration and resolves environment
// variable references for sensitive values.
package config

import (
	"fmt"
	"os"
	"strings"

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

// ProviderConfig holds the connection and model settings for a single LLM provider.
type ProviderConfig struct {
	BaseURL         string `yaml:"base_url"`
	Region          string `yaml:"region"`
	APIKey          string `yaml:"api_key"`
	CompletionModel string `yaml:"completion_model"`
	EmbeddingModel  string `yaml:"embedding_model"`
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
	return nil
}

// resolveEnv walks configuration values and replaces any ${ENV_VAR} reference
// with the corresponding environment variable value.
func resolveEnv(cfg *Config) {
	for name, provider := range cfg.LLM.Providers {
		provider.BaseURL = expandEnv(provider.BaseURL)
		provider.Region = expandEnv(provider.Region)
		provider.APIKey = expandEnv(provider.APIKey)
		provider.CompletionModel = expandEnv(provider.CompletionModel)
		provider.EmbeddingModel = expandEnv(provider.EmbeddingModel)
		cfg.LLM.Providers[name] = provider
	}
}

// expandEnv resolves a value of the form ${VAR} from the environment. Values
// that are not wrapped in ${...} are returned unchanged.
func expandEnv(value string) string {
	if strings.HasPrefix(value, "${") && strings.HasSuffix(value, "}") {
		key := value[2 : len(value)-1]
		return os.Getenv(key)
	}
	return value
}
