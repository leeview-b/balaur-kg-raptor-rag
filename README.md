# balaur-kg-raptor-rag
A RAG engine that routes queries between Knowledge Graph traversal and RAPTOR hierarchical retrieval for token-efficient, context-rich generation over knowledge bases.

The routing logic picks a retrieval strategy based on the type of question being asked. Factual, entity-centric queries — e.g. *"what techniques does APT29 use?"* — are answered by traversing the structured Knowledge Graph, following concrete relationships between entities. Open-ended, reasoning-heavy queries — e.g. *"how would you defend against FIN6's exfiltration approach?"* — are answered by RAPTOR, which retrieves from hierarchical summaries that span multiple documents. Matching each query to the strategy it's best suited for keeps answers grounded while minimizing the tokens sent to the LLM.

## Phase 1: Skeleton + LLM Middleware

This phase establishes the project skeleton and the provider-agnostic LLM layer that the rest of the engine builds on. Configuration is loaded from `config.yaml` (with `${ENV_VAR}` substitution for secrets like API keys), and a `Router` dispatches completion/embedding requests to a named `Provider` implementation. The only backend wired up so far is Ollama, talking to a local instance over its REST API using the standard library `net/http`, no web framework, no external HTTP client.

A minimal HTTP server exposes three endpoints for exercising the middleware: `GET /api/health`, `POST /api/test/complete`, and `POST /api/test/embed`. These are temporary verification endpoints — there is no KG or RAPTOR routing yet. Token usage and latency are captured per call and emitted as structured `slog` logs. The server runs on the configured port (8080 by default) with graceful shutdown on SIGINT/SIGTERM.

### Prerequisites

- Go 1.26+
- [Ollama](https://ollama.com) running locally, with the models pulled:
  ```bash
  ollama pull gemma3:4b
  ollama pull nomic-embed-text
  ```

### Running

```bash
make run          # or: go run ./cmd/server
make build        # compile to bin/balaur
make test         # go test ./...
```

### Endpoints

```bash
curl http://localhost:8080/api/health

curl -X POST http://localhost:8080/api/test/complete \
  -H "Content-Type: application/json" \
  -d '{"prompt": "What is MITRE ATT&CK? Answer in one sentence."}'

curl -X POST http://localhost:8080/api/test/embed \
  -H "Content-Type: application/json" \
  -d '{"text": "Advanced Persistent Threat group targeting government entities"}'
```

Both `test` endpoints accept an optional `"provider"` field; when omitted, the default provider from `config.yaml` is used.
