package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Default per-request timeouts, used when the config supplies a non-positive
// value. They are deliberately generous: RAPTOR summarization of a large cluster
// on a CPU-bound Ollama can take well over a minute, and a cold model load makes
// the first embedding batch slow. Override via config (see ProviderConfig) to
// tune for a given deployment.
const (
	defaultCompletionTimeout = 120 * time.Second
	defaultEmbeddingTimeout  = 60 * time.Second
)

// OllamaProvider implements Provider against a local Ollama REST API.
type OllamaProvider struct {
	baseURL           string
	completionModel   string
	embeddingModel    string
	completionTimeout time.Duration
	embeddingTimeout  time.Duration
	httpClient        *http.Client
}

// NewOllamaProvider constructs an OllamaProvider for the given base URL and
// models. A non-positive completionTimeout or embeddingTimeout falls back to the
// package default, so callers that do not tune timeouts still get sane values.
func NewOllamaProvider(baseURL, completionModel, embeddingModel string, completionTimeout, embeddingTimeout time.Duration) *OllamaProvider {
	if completionTimeout <= 0 {
		completionTimeout = defaultCompletionTimeout
	}
	if embeddingTimeout <= 0 {
		embeddingTimeout = defaultEmbeddingTimeout
	}
	return &OllamaProvider{
		baseURL:           strings.TrimRight(baseURL, "/"),
		completionModel:   completionModel,
		embeddingModel:    embeddingModel,
		completionTimeout: completionTimeout,
		embeddingTimeout:  embeddingTimeout,
		httpClient:        &http.Client{},
	}
}

// Name returns the provider identifier.
func (p *OllamaProvider) Name() string { return "ollama" }

// ollamaGenerateRequest is the body sent to Ollama's /api/generate endpoint.
type ollamaGenerateRequest struct {
	Model   string             `json:"model"`
	Prompt  string             `json:"prompt"`
	System  string             `json:"system,omitempty"`
	Stream  bool               `json:"stream"`
	Options ollamaGenerateOpts `json:"options"`
}

type ollamaGenerateOpts struct {
	Temperature float64 `json:"temperature"`
	NumPredict  int     `json:"num_predict"`
}

// ollamaGenerateResponse is the response from Ollama's /api/generate endpoint.
type ollamaGenerateResponse struct {
	Model           string `json:"model"`
	Response        string `json:"response"`
	Done            bool   `json:"done"`
	TotalDuration   int64  `json:"total_duration"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	EvalCount       int    `json:"eval_count"`
}

// Complete sends a prompt to Ollama and returns the completion with token usage.
func (p *OllamaProvider) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	body := ollamaGenerateRequest{
		Model:  p.completionModel,
		Prompt: req.UserPrompt,
		System: req.SystemPrompt,
		Stream: false,
		Options: ollamaGenerateOpts{
			Temperature: req.Temperature,
			NumPredict:  req.MaxTokens,
		},
	}

	var out ollamaGenerateResponse
	if err := p.doJSON(ctx, p.completionTimeout, "/api/generate", body, &out); err != nil {
		return nil, fmt.Errorf("ollama completion: %w", err)
	}

	latencyMs := out.TotalDuration / int64(time.Millisecond)
	slog.Info("ollama completion",
		"model", out.Model,
		"latency_ms", latencyMs,
		"input_tokens", out.PromptEvalCount,
		"output_tokens", out.EvalCount,
	)

	return &CompletionResponse{
		Content:      out.Response,
		InputTokens:  out.PromptEvalCount,
		OutputTokens: out.EvalCount,
		Model:        out.Model,
		LatencyMs:    latencyMs,
	}, nil
}

// ollamaEmbedRequest is the body sent to Ollama's /api/embed endpoint.
type ollamaEmbedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

// ollamaEmbedResponse is the response from Ollama's /api/embed endpoint.
type ollamaEmbedResponse struct {
	Model      string      `json:"model"`
	Embeddings [][]float64 `json:"embeddings"`
}

// Embed generates embeddings for the given texts in a single batch request.
func (p *OllamaProvider) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	body := ollamaEmbedRequest{
		Model: p.embeddingModel,
		Input: texts,
	}

	start := time.Now()
	var out ollamaEmbedResponse
	if err := p.doJSON(ctx, p.embeddingTimeout, "/api/embed", body, &out); err != nil {
		return nil, fmt.Errorf("ollama embed: %w", err)
	}

	slog.Info("ollama embed",
		"model", out.Model,
		"latency_ms", time.Since(start).Milliseconds(),
		"count", len(out.Embeddings),
	)

	return out.Embeddings, nil
}

// doJSON encodes reqBody as JSON, POSTs it to the given path with the supplied
// timeout, and decodes a successful JSON response into out.
func (p *OllamaProvider) doJSON(ctx context.Context, timeout time.Duration, path string, reqBody, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshaling request: %w", err)
	}

	url := p.baseURL + path
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("calling %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s returned status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}

	return nil
}
