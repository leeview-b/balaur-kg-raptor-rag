# 🐉 balaur-kg-raptor-rag

A RAG engine that routes queries between Knowledge Graph traversal and RAPTOR hierarchical retrieval for token-efficient, context-rich generation over knowledge bases.

The routing logic picks a retrieval strategy based on the type of question being asked. Factual, entity-centric queries — e.g. *"what techniques does APT29 use?"* — are answered by traversing the structured Knowledge Graph, following concrete relationships between entities. Open-ended, reasoning-heavy queries — e.g. *"how would you defend against FIN6's exfiltration approach?"* — are answered by RAPTOR, which retrieves from hierarchical summaries that span multiple documents. Matching each query to the strategy it's best suited for keeps answers grounded while minimizing the tokens sent to the LLM.

## What This Does

balaur ingests MITRE ATT&CK threat intelligence — structured STIX JSON plus unstructured adversary reports — and builds a knowledge graph of threat actors, techniques, and mitigations. It answers analyst queries using two retrieval strategies: **Knowledge Graph traversal** for entity-centric lookups (*"what techniques does APT29 use?"*) and **RAPTOR hierarchical summarization** for open-ended analytical reasoning (*"how would you defend against FIN6's exfiltration approach?"*). An LLM classifier routes each query to the strategy it's best suited for, keeping answers grounded while minimizing tokens sent to the model.

## Architecture

```
Documents ──→ Ingest ──→ Knowledge Graph (SQLite)
                              │
User Query ──→ LLM Router ──→ KG-RAG ──or──→ RAPTOR
                              │                  │
                              └──→ Context Assembly ──→ LLM ──→ Answer
```

Built and working today:

- **Storage (SQLite)** — schema, migrations, and a repository covering documents, chunks, entities, relationships, RAPTOR clusters, feedback, and query metrics. Embeddings are stored as BLOBs. The database is created automatically on first run.
- **LLM layer** — a provider-agnostic `Provider` interface and `Router` that dispatches completion/embedding calls to a named backend. Ollama is the only backend wired up so far, talking to a local instance over its REST API using only the standard library.
- **HTTP server** — `net/http`, no framework. Serves a health endpoint (with live DB stats) and temporary endpoints for exercising the LLM layer. Per-call token usage and latency are emitted as structured `slog` logs; graceful shutdown on SIGINT/SIGTERM.

Ingestion, graph traversal, RAPTOR clustering, and the query pipeline are not built yet — see the [Roadmap](#roadmap).

## Quick Start

**Prerequisites:**

- Go 1.22+
- A C compiler (required by the SQLite driver — comes with Xcode CLI tools on macOS, `apt install gcc` on Linux)
- [Ollama](https://ollama.com) running locally with the required models:
  ```bash
  ollama pull gemma3:4b
  ollama pull nomic-embed-text
  ```

**Run it:**

```bash
git clone https://github.com/liviubutan/balaur-kg-raptor-rag.git
cd balaur-kg-raptor-rag
make build
make run
```

**Verify:**

```bash
curl http://localhost:8080/api/health
```

```json
{
  "status": "ok",
  "default_provider": "ollama",
  "db": {
    "documents": 0,
    "chunks": 0,
    "entities": 0,
    "relationships": 0,
    "queries": 0,
    "entity_counts": {}
  }
}
```

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/health` | Health check with live database stats |
| POST | `/api/test/complete` | Run an LLM completion (temporary verification endpoint) |
| POST | `/api/test/embed` | Generate an embedding (temporary verification endpoint) |

Both `test` endpoints accept an optional `"provider"` field; when omitted, the default provider from `config.yaml` is used.

## Configuration

```yaml
server:
  port: 8080

database:
  path: balaur.db

llm:
  default: ollama
  providers:
    ollama:
      base_url: http://localhost:11434
      completion_model: gemma3:4b
      embedding_model: nomic-embed-text
    bedrock:
      region: us-east-1
      completion_model: anthropic.claude-3-haiku-20240307-v1:0
      embedding_model: amazon.titan-embed-text-v2:0
    anthropic:
      api_key: ${ANTHROPIC_API_KEY}
      completion_model: claude-sonnet-4-6
```

Any value of the form `${ENV_VAR}` is resolved from the environment at load time, so secrets like API keys stay out of the file. The SQLite database at `database.path` (`balaur.db` by default) is created automatically on first run and is gitignored.

## Tech Stack

- **Go** — standard library `net/http`, no web framework
- **SQLite** — via [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) (CGO)
- **Ollama** — local LLM for completions and embeddings
- **Planned:** AWS Bedrock and Anthropic provider support

## Roadmap

- [x] Phase 1: LLM Middleware (provider-agnostic interface, Ollama client)
- [x] Phase 2: Storage Layer 
- [ ] Phase 3: STIX Ingestion + Knowledge Graph
- [ ] Phase 4: Markdown Ingestion + RAPTOR Tree
- [ ] Phase 5: Retrieval and Query Pipeline
- [ ] Phase 6: Feedback and metrics
- [ ] Phase 7: Web UI (D3.js graph visualization)
- [ ] Phase 8: Evaluation Harness

## License

Licensed under the [Apache License 2.0](LICENSE).
