// Command server is balaur's HTTP entry point. It wires up configuration, the
// LLM router, and a minimal set of routes for verifying the LLM middleware.
package main

import (
	"context"
	"crypto/subtle"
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

// HTTP server timeouts guard against slow-client and connection-exhaustion
// attacks. WriteTimeout is a backstop for ordinary responses; the Markdown
// ingest handler clears its own write deadline (via http.ResponseController)
// because embedding can take several minutes.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 120 * time.Second
)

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
	registered := registerProviders(router, cfg.LLM.Providers)
	// config validation guarantees the default has a config entry, but not that
	// it has an implementation. Fail fast rather than serving with a nil default
	// provider that would only surface at the first LLM call.
	if router.DefaultProvider() == nil {
		return fmt.Errorf("default llm provider %q is configured but not implemented", cfg.LLM.Default)
	}

	kg := graph.NewGraph()
	if err := kg.LoadFromDB(context.Background(), repo); err != nil {
		return fmt.Errorf("loading knowledge graph: %w", err)
	}
	slog.Info("knowledge graph ready", "nodes", kg.NodeCount(), "edges", kg.EdgeCount())

	srv := &server{
		router:          router,
		repo:            repo,
		graph:           kg,
		defaultProvider: cfg.LLM.Default,
		reportsDir:      defaultReportsDir,
		stixDir:         defaultStixDir,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", srv.handleHealth)

	// The /api/test/* endpoints run arbitrary prompts/text through the configured
	// LLM (a cost-amplification and DoS surface), so they are debug-only and
	// registered only when explicitly enabled. Default off = secure default.
	if cfg.Server.EnableDebugEndpoints {
		mux.HandleFunc("POST /api/test/complete", srv.handleComplete)
		mux.HandleFunc("POST /api/test/embed", srv.handleEmbed)
		slog.Warn("debug endpoints enabled — /api/test/* run arbitrary prompts through the LLM; do not enable on an exposed deployment")
	}

	mux.HandleFunc("POST /api/ingest/stix", srv.handleIngestSTIX)
	mux.HandleFunc("POST /api/ingest/markdown", srv.handleIngestMarkdown)
	mux.HandleFunc("GET /api/graph/stats", srv.handleGraphStats)
	mux.HandleFunc("GET /api/graph/entities", srv.handleGraphEntities)
	mux.HandleFunc("GET /api/graph/search", srv.handleGraphSearch)
	mux.HandleFunc("GET /api/graph/entity/{id}", srv.handleGraphEntity)
	mux.HandleFunc("GET /api/graph/traverse", srv.handleGraphTraverse)
	mux.HandleFunc("GET /api/graph/path", srv.handleGraphPath)

	// Auth is innermost of the cross-cutting layers so rejected requests are
	// still size-limited and logged. When no key is configured the server runs
	// open (localhost dev default) with a startup warning.
	var handler http.Handler = mux
	if cfg.Server.APIKey != "" {
		handler = requireAPIKey(cfg.Server.APIKey, handler)
		slog.Info("API-key authentication enabled")
	} else {
		slog.Warn("no server.api_key configured — all endpoints are unauthenticated; set one (behind TLS) before exposing beyond localhost")
	}
	// logRequests is outermost so it records every request, including those
	// rejected by the body-size limit or the auth layer.
	handler = logRequests(limitBody(handler))

	httpServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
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
	reportsDir      string // base directory Markdown ingest paths are constrained to
	stixDir         string // base directory STIX ingest paths are constrained to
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

// Defaults for the /api/test/* debug endpoints, which exercise the LLM
// middleware without the full RAG pipeline.
const (
	testCompletionMaxTokens   = 1024
	testCompletionTemperature = 0.7
	embedPreviewDims          = 5 // leading dimensions echoed back by /api/test/embed
)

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
		MaxTokens:   testCompletionMaxTokens,
		Temperature: testCompletionTemperature,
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
	if len(preview) > embedPreviewDims {
		preview = preview[:embedPreviewDims]
	}

	writeJSON(w, http.StatusOK, embedResponse{
		Model:      provider.Name(),
		Dimensions: len(vec),
		Preview:    preview,
	})
}

// requireAPIKey enforces a static bearer token on every endpoint except the
// health probe (which stays open for liveness checks). The comparison is
// constant-time to avoid leaking the key through response timing.
//
// This is a minimal perimeter, not a substitute for transport security: because
// there is no in-process TLS, the key travels in the clear unless a terminating
// proxy (nginx/Caddy/ALB) fronts the server. Enable it — behind such a proxy —
// before this is reachable from anywhere but localhost.
func requireAPIKey(key string, next http.Handler) http.Handler {
	want := []byte("Bearer " + key)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			next.ServeHTTP(w, r)
			return
		}
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			writeError(w, http.StatusUnauthorized, errors.New("missing or invalid API key"))
			return
		}
		next.ServeHTTP(w, r)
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
