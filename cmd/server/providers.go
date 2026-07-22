// providers.go maps configured LLM provider names to their constructors, so
// registration is data-driven: main.go iterates the configured providers and
// builds each one that has a factory here, rather than hardcoding a per-backend
// branch. Adding a backend (bedrock, anthropic) is a single entry in the map.

package main

import (
	"log/slog"
	"sort"
	"time"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/config"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
)

// providerFactory builds an llm.Provider from its resolved config entry.
type providerFactory func(config.ProviderConfig) llm.Provider

// providerFactories maps a configured provider name to its constructor. Only
// backends with an implementation appear here; bedrock and anthropic are valid
// config entries but not yet wired, so they are intentionally absent and get
// skipped (with a warning) at registration time.
var providerFactories = map[string]providerFactory{
	"ollama": func(c config.ProviderConfig) llm.Provider {
		return llm.NewOllamaProvider(
			c.BaseURL, c.CompletionModel, c.EmbeddingModel,
			time.Duration(c.CompletionTimeoutSeconds)*time.Second,
			time.Duration(c.EmbeddingTimeoutSeconds)*time.Second,
		)
	},
}

// registerProviders builds and registers every configured provider that has a
// known factory, returning the names actually registered (sorted, for stable
// startup logging). Configured providers without a factory are logged and
// skipped rather than silently ignored, closing the gap between what config.yaml
// advertises and what is actually wired.
func registerProviders(router *llm.Router, providers map[string]config.ProviderConfig) []string {
	registered := make([]string, 0, len(providers))
	for name, pc := range providers {
		factory, ok := providerFactories[name]
		if !ok {
			slog.Warn("configured llm provider has no implementation; skipping",
				"provider", name)
			continue
		}
		router.Register(factory(pc))
		registered = append(registered, name)
	}
	sort.Strings(registered)
	return registered
}
