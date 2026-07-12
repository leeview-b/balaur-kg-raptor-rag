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
	Server ServerConfig `yaml:"server"`
	LLM    LLMConfig    `yaml:"llm"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port int `yaml:"port"`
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

	return &cfg, nil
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
