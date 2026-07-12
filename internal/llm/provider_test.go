package llm

import (
	"context"
	"testing"
)

// fakeProvider is a minimal Provider implementation for exercising the Router.
type fakeProvider struct {
	name string
}

func (f *fakeProvider) Complete(context.Context, CompletionRequest) (*CompletionResponse, error) {
	return &CompletionResponse{Content: "ok", Model: f.name}, nil
}

func (f *fakeProvider) Embed(context.Context, []string) ([][]float64, error) {
	return [][]float64{{0.1, 0.2}}, nil
}

func (f *fakeProvider) Name() string { return f.name }

func TestRouter_GetProviderByName(t *testing.T) {
	r := NewRouter("ollama")
	r.Register(&fakeProvider{name: "ollama"})
	r.Register(&fakeProvider{name: "bedrock"})

	p, err := r.GetProvider("bedrock")
	if err != nil {
		t.Fatalf("GetProvider(bedrock): %v", err)
	}
	if p.Name() != "bedrock" {
		t.Errorf("expected bedrock, got %q", p.Name())
	}
}

func TestRouter_EmptyNameUsesDefault(t *testing.T) {
	r := NewRouter("ollama")
	r.Register(&fakeProvider{name: "ollama"})

	p, err := r.GetProvider("")
	if err != nil {
		t.Fatalf("GetProvider(\"\"): %v", err)
	}
	if p.Name() != "ollama" {
		t.Errorf("expected default ollama, got %q", p.Name())
	}
}

func TestRouter_UnknownProviderErrors(t *testing.T) {
	r := NewRouter("ollama")
	r.Register(&fakeProvider{name: "ollama"})

	if _, err := r.GetProvider("nonexistent"); err == nil {
		t.Fatal("expected error for unknown provider, got nil")
	}
}

func TestRouter_DefaultProvider(t *testing.T) {
	r := NewRouter("ollama")
	if r.DefaultProvider() != nil {
		t.Error("expected nil default provider before registration")
	}
	r.Register(&fakeProvider{name: "ollama"})
	if p := r.DefaultProvider(); p == nil || p.Name() != "ollama" {
		t.Errorf("expected ollama default provider, got %v", p)
	}
}
