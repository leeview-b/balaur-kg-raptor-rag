// Command server is balaur's HTTP entry point. It wires up configuration, the
// LLM router, and a minimal set of routes for verifying the LLM middleware.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/liviubutan/balaur-kg-raptor-rag/internal/config"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/graph"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/llm"
	"github.com/liviubutan/balaur-kg-raptor-rag/internal/storage"
)

// maxRequestBytes caps the size of a request body to protect against memory
// exhaustion from oversized or malicious payloads.
const maxRequestBytes = 1 << 20 // 1 MiB

func main() {
	if err := run(); err != nil {
		slog.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load("config.yaml")
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	db, err := storage.NewDB(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("initializing database: %w", err)
	}
	defer db.Close()
	repo := storage.NewRepository(db)

	router := llm.NewRouter(cfg.LLM.Default)

	if oc, ok := cfg.LLM.Providers["ollama"]; ok {
		router.Register(llm.NewOllamaProvider(oc.BaseURL, oc.CompletionModel, oc.EmbeddingModel))
	}

	kg := graph.NewGraph()
	if err := kg.LoadFromDB(context.Background(), repo); err != nil {
		return fmt.Errorf("loading knowledge graph: %w", err)
	}
	slog.Info("knowledge graph ready", "nodes", kg.NodeCount(), "edges", kg.EdgeCount())

	srv := &server{router: router, repo: repo, graph: kg, defaultProvider: cfg.LLM.Default}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", srv.handleHealth)
	mux.HandleFunc("POST /api/test/complete", srv.handleComplete)
	mux.HandleFunc("POST /api/test/embed", srv.handleEmbed)

	mux.HandleFunc("POST /api/ingest/stix", srv.handleIngestSTIX)
	mux.HandleFunc("GET /api/graph/stats", srv.handleGraphStats)
	mux.HandleFunc("GET /api/graph/entities", srv.handleGraphEntities)
	mux.HandleFunc("GET /api/graph/search", srv.handleGraphSearch)
	mux.HandleFunc("GET /api/graph/entity/{id}", srv.handleGraphEntity)
	mux.HandleFunc("GET /api/graph/traverse", srv.handleGraphTraverse)
	mux.HandleFunc("GET /api/graph/path", srv.handleGraphPath)

	// logRequests is outermost so it records every request, including those
	// rejected by the body-size limit.
	handler := logRequests(limitBody(mux))

	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.Server.Port),
		Handler: handler,
	}

	registered := make([]string, 0, len(cfg.LLM.Providers))
	for name := range cfg.LLM.Providers {
		if _, err := router.GetProvider(name); err == nil {
			registered = append(registered, name)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("starting balaur server",
			"port", cfg.Server.Port,
			"default_provider", cfg.LLM.Default,
			"registered_providers", registered,
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		slog.Info("shutdown signal received, draining connections")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	slog.Info("server stopped")
	return nil
}

// server holds the dependencies shared across HTTP handlers.
type server struct {
	router          *llm.Router
	repo            *storage.Repository
	graph           *graph.Graph
	defaultProvider string
}

// healthResponse is the payload returned by the health endpoint. It preserves
// the original status/default_provider shape and adds live database stats.
type healthResponse struct {
	Status          string           `json:"status"`
	DefaultProvider string           `json:"default_provider"`
	DB              *storage.DBStats `json:"db"`
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	stats, err := s.repo.GetStats(r.Context())
	if err != nil {
		writeServerError(w, fmt.Errorf("gathering db stats: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:          "ok",
		DefaultProvider: s.defaultProvider,
		DB:              stats,
	})
}

type completeRequest struct {
	Prompt   string `json:"prompt"`
	Provider string `json:"provider"`
}

func (s *server) handleComplete(w http.ResponseWriter, r *http.Request) {
	var req completeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Prompt == "" {
		writeError(w, http.StatusBadRequest, errors.New("prompt is required"))
		return
	}

	provider, err := s.router.GetProvider(req.Provider)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	resp, err := provider.Complete(r.Context(), llm.CompletionRequest{
		UserPrompt:  req.Prompt,
		MaxTokens:   1024,
		Temperature: 0.7,
	})
	if err != nil {
		writeServerError(w, fmt.Errorf("completion via %q: %w", provider.Name(), err))
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

type embedRequest struct {
	Text     string `json:"text"`
	Provider string `json:"provider"`
}

type embedResponse struct {
	Model      string    `json:"model"`
	Dimensions int       `json:"dimensions"`
	Preview    []float64 `json:"preview"`
}

func (s *server) handleEmbed(w http.ResponseWriter, r *http.Request) {
	var req embedRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Text == "" {
		writeError(w, http.StatusBadRequest, errors.New("text is required"))
		return
	}

	provider, err := s.router.GetProvider(req.Provider)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	embeddings, err := provider.Embed(r.Context(), []string{req.Text})
	if err != nil {
		writeServerError(w, fmt.Errorf("embed via %q: %w", provider.Name(), err))
		return
	}
	if len(embeddings) == 0 {
		writeServerError(w, fmt.Errorf("provider %q returned no embeddings", provider.Name()))
		return
	}

	vec := embeddings[0]
	preview := vec
	if len(preview) > 5 {
		preview = preview[:5]
	}

	writeJSON(w, http.StatusOK, embedResponse{
		Model:      provider.Name(),
		Dimensions: len(vec),
		Preview:    preview,
	})
}

// limitBody caps the size of each request body, protecting handlers from
// oversized payloads. Reads beyond the limit fail with an *http.MaxBytesError.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		next.ServeHTTP(w, r)
	})
}

// logRequests emits a structured audit log line for every request, capturing
// method, path, status, response size, latency, and client address. Request
// and response bodies are intentionally not logged, as they may carry
// sensitive prompt content.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote_addr", r.RemoteAddr,
		)
	})
}

// statusRecorder wraps http.ResponseWriter to capture the status code and
// number of bytes written for audit logging.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wroteHeader = true
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// decodeJSON decodes the request body into dst. On failure it writes an
// appropriate error response (413 if the body exceeds the size limit, 400
// otherwise) and returns false so the handler can return early.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Errorf("request body exceeds %d bytes", maxErr.Limit))
			return false
		}
		writeError(w, http.StatusBadRequest, fmt.Errorf("decoding request: %w", err))
		return false
	}
	return true
}

// writeJSON writes v as a JSON response with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("encoding response", "err", err)
	}
}

// writeError writes err as a JSON error response. Use it for client errors
// (4xx) where the message is safe and actionable for the caller.
func writeError(w http.ResponseWriter, status int, err error) {
	slog.Error("request failed", "status", status, "err", err)
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// writeServerError logs the full internal error but returns a generic message
// to the client, so upstream details (provider URLs, backend status) are never
// leaked across the trust boundary.
func writeServerError(w http.ResponseWriter, err error) {
	slog.Error("request failed", "status", http.StatusInternalServerError, "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
}
