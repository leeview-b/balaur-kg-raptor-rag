// Package llm defines the provider-agnostic LLM abstraction used throughout
// balaur, along with a Router for dispatching requests to named providers.
package llm

import (
	"context"
	"fmt"
)

// Provider is the interface that all LLM backends must implement.
type Provider interface {
	// Complete sends a prompt to the LLM and returns a completion.
	Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error)

	// Embed generates vector embeddings for one or more texts.
	Embed(ctx context.Context, texts []string) ([][]float64, error)

	// Name returns the provider identifier (e.g., "ollama", "bedrock", "anthropic").
	Name() string
}

// CompletionRequest is a single completion request to a Provider.
type CompletionRequest struct {
	SystemPrompt string
	UserPrompt   string
	MaxTokens    int
	Temperature  float64
}

// CompletionResponse is the result of a completion, including token usage and timing.
type CompletionResponse struct {
	Content      string
	InputTokens  int
	OutputTokens int
	Model        string
	LatencyMs    int64
}

// Router manages multiple LLM providers and routes requests to the appropriate one.
type Router struct {
	providers       map[string]Provider
	defaultProvider string
}

// NewRouter creates a Router with the given default provider name.
func NewRouter(defaultProvider string) *Router {
	return &Router{
		providers:       make(map[string]Provider),
		defaultProvider: defaultProvider,
	}
}

// Register adds a provider to the router, keyed by its Name.
func (r *Router) Register(provider Provider) {
	r.providers[provider.Name()] = provider
}

// GetProvider returns the named provider, or the default provider if name is empty.
// It returns an error if the requested provider is not registered.
func (r *Router) GetProvider(name string) (Provider, error) {
	if name == "" {
		name = r.defaultProvider
	}
	provider, ok := r.providers[name]
	if !ok {
		return nil, fmt.Errorf("llm provider %q is not registered", name)
	}
	return provider, nil
}

// DefaultProvider returns the default provider, or nil if it is not registered.
func (r *Router) DefaultProvider() Provider {
	return r.providers[r.defaultProvider]
}
