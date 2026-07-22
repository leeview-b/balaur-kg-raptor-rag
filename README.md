# 🐉 balaur-kg-raptor-rag

A RAG engine that routes queries between Knowledge Graph traversal and RAPTOR hierarchical retrieval for token-efficient, context-rich generation over knowledge bases.

The routing logic picks a retrieval strategy based on the type of question being asked. Factual, entity-centric queries — e.g. *"what techniques does APT29 use?"* — are answered by traversing the structured Knowledge Graph, following concrete relationships between entities. Open-ended, reasoning-heavy queries — e.g. *"how would you defend against FIN6's exfiltration approach?"* — are answered by RAPTOR, which retrieves from hierarchical summaries that span multiple documents. Matching each query to the strategy it's best suited for keeps answers grounded while minimizing the tokens sent to the LLM.

## What This Does

balaur ingests MITRE ATT&CK threat intelligence — structured STIX JSON plus unstructured adversary reports — and builds a knowledge graph of threat actors, techniques, and mitigations. It answers analyst queries using two retrieval strategies: **Knowledge Graph traversal** for entity-centric lookups (*"what techniques does APT29 use?"*) and **RAPTOR hierarchical summarization** for open-ended analytical reasoning (*"how would you defend against FIN6's exfiltration approach?"*). An LLM classifier routes each query to the strategy it's best suited for, keeping answers grounded while minimizing tokens sent to the model.

The second retrieval head is now built: Markdown adversary emulation reports are semantically chunked, embedded via a concurrent worker pool, and organized into a two-level RAPTOR tree — chunks clustered by embedding similarity, each cluster summarized by an LLM. This runs alongside the STIX knowledge graph, giving the system two independent retrieval paths over the same store.

## Architecture

```
STIX JSON ──→ Parse ──────────────→ Knowledge Graph ─┐
Markdown ───→ Chunk → Embed → RAPTOR Tree ────────────┤
                                                      │ (SQLite)
                                              [Phase 5: Query Pipeline]
User Query ──→ LLM Router ──→ KG-RAG or RAPTOR ──→ Context → LLM → Answer
```

Built and working today:

- **Storage (SQLite)** — schema, migrations, and a repository covering documents, chunks, entities, relationships, RAPTOR clusters, feedback, and query metrics. Embeddings are stored as BLOBs. The database is created automatically on first run.
- **LLM layer** — a provider-agnostic `Provider` interface and `Router` that dispatches completion/embedding calls to a named backend. Ollama is the only backend wired up so far, talking to a local instance over its REST API using only the standard library.
- **STIX ingestion** — parses the MITRE ATT&CK `enterprise-attack.json` (STIX 2.1 bundle) into entities and relationships. It maps STIX object and relationship types onto the storage enums, prepends ATT&CK IDs to technique names (`T1566.001 - Spearphishing Attachment`), skips revoked/deprecated objects and dangling references, and chunks each entity description for later embedding. Re-ingesting the same file is a no-op — entities and edges are deduplicated.
- **Knowledge graph** — a thread-safe, in-memory adjacency list built from the stored entities and relationships. Supports direction-aware BFS traversal with a depth limit (outgoing, incoming, or both), multi-seed subgraph expansion, shortest-path finding, and scored name/type/ATT&CK-ID search. Reloaded from the database after each ingestion.
- **Markdown ingestion** — a semantic chunker that splits adversary emulation reports on heading boundaries, keeps tables and fenced code blocks intact, merges short sections, and overlaps adjacent chunks by whole sentences for coherence.
- **Embedding + RAPTOR tree** — a bounded concurrent worker pool embeds every chunk still lacking a vector (Markdown chunks plus STIX entity descriptions), then builds a per-document two-level hierarchy: level-0 chunks are clustered by embedding similarity (k-means), each cluster is summarized by the LLM, and the summaries are embedded as level-1 chunks for retrieval.
- **HTTP server** — `net/http`, no framework. Serves a health endpoint (with live DB stats), the STIX/Markdown ingestion and graph query endpoints, and optional debug endpoints for exercising the LLM layer. Graph endpoints return D3.js-ready `nodes`/`edges` JSON. Per-call token usage and latency are emitted as structured `slog` logs; graceful shutdown on SIGINT/SIGTERM.

The query pipeline that routes between KG-RAG and RAPTOR is not built yet — see the [Roadmap](#roadmap).

## Quick Start

**Prerequisites:**

- Go 1.22+
- A C compiler (required by the SQLite driver — comes with Xcode CLI tools on macOS, `apt install gcc` on Linux)
- [Ollama](https://ollama.com) running locally with both required models:
  ```bash
  ollama pull gemma3:4b         # completions + RAPTOR cluster summarization
  ollama pull nomic-embed-text  # embeddings for all chunks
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
| GET | `/api/health` | Health check + live DB stats (always unauthenticated) |
| POST | `/api/test/complete` | LLM completion passthrough — debug only, off by default |
| POST | `/api/test/embed` | Embedding passthrough — debug only, off by default |
| POST | `/api/ingest/stix` | Ingest STIX bundle (`{"filepath": "..."}` under `data/stix/`); reloads graph |
| POST | `/api/ingest/markdown` | Ingest Markdown report (`{"filepath": "..."}` under `data/reports/`); chunk → embed → RAPTOR |
| GET | `/api/graph/stats` | Node/edge counts + per-type entity breakdown |
| GET | `/api/graph/entities` | List entities (`?type=`, `?limit=`, `?offset=`) |
| GET | `/api/graph/search` | Search entities by name or ATT&CK ID (`?q=&limit=`) |
| GET | `/api/graph/entity/{id}` | Entity + 1-hop neighborhood (D3.js-ready payload) |
| GET | `/api/graph/traverse` | BFS traversal (`?start=&depth=&direction=outgoing\|incoming\|both`) |
| GET | `/api/graph/path` | Shortest path between two entities (`?from=&to=`) |

When `server.api_key` is set in config, all endpoints except `/api/health` require an `Authorization: Bearer <key>` header.

The `/api/test/*` endpoints run arbitrary prompts/text through the configured LLM (a cost-amplification and DoS surface), so they are **off by default** and must be enabled via `server.enable_debug_endpoints`. When enabled, both accept an optional `"provider"` field; when omitted, the default provider from `config.yaml` is used.

Both ingest endpoints constrain `"filepath"` to a base directory (`data/reports/` for Markdown, `data/stix/` for STIX): absolute paths, `..` segments, and anything resolving outside the base are rejected with **400** before the filesystem is touched. Ingestion is single-flighted across both endpoints — a request arriving while another ingest runs returns **409**.

Graph endpoints return errors as `{"error": "message"}` with predictable status codes: **400** for bad or missing parameters, **404** for an unknown entity/node, **422** for a valid request that cannot be fulfilled (e.g. no path between two nodes), and **500** for internal errors.

### Ingesting ATT&CK data

Download the STIX bundle from the [MITRE ATT&CK STIX repo](https://github.com/mitre-attack/attack-stix-data) (the `enterprise-attack/` directory), then ingest it:

```bash
curl -X POST http://localhost:8080/api/ingest/stix \
  -H "Content-Type: application/json" \
  -d '{"filepath": "data/stix/enterprise-attack.json"}'
```

On MITRE ATT&CK Enterprise v19.1 (~51 MB) this loads ~1,800 entities and ~20,000 relationships (after filtering ~400 revoked/deprecated objects and ~850 dangling references); ingestion and the in-memory graph load take well under a second. Then explore the graph:

```bash
curl "http://localhost:8080/api/graph/search?q=APT29&limit=5"
curl "http://localhost:8080/api/graph/traverse?start={apt29-id}&depth=2&direction=outgoing"
```

### Adversary Emulation Reports (Markdown)

Download reports from the [MITRE Adversary Emulation Library](https://github.com/center-for-threat-informed-defense/adversary_emulation_library). Place `.md` files in `data/reports/` (suggested starting set: APT29, FIN6) — see `data/reports/README.md` for details. Then ingest one:

```bash
# Ingest a Markdown adversary report
curl -X POST http://localhost:8080/api/ingest/markdown \
  -H "Content-Type: application/json" \
  -d '{"filepath": "data/reports/apt29_report.md"}'
```

> **First Markdown ingestion:** embeds ALL unembedded chunks, including ~1,792 entity-description chunks from STIX ingestion. Expect several minutes on first run. The server logs progress every 100 chunks. Subsequent ingestions only embed new content.

When `server.api_key` is set, add `-H "Authorization: Bearer <your-key>"` to each request above.

## Configuration

```yaml
server:
  port: 8080
  # api_key: ${BALAUR_API_KEY}      # Optional static bearer token required on every
  #                                 # endpoint except /api/health. Empty (default) =
  #                                 # unauthenticated, which is only safe on localhost.
  #                                 # No in-process TLS: front it with a terminating
  #                                 # proxy before exposing beyond localhost.
  # enable_debug_endpoints: false   # Register /api/test/* (raw LLM passthrough).
  #                                 # Default off; keep off on any exposed build.

database:
  path: balaur.db

llm:
  default: ollama
  providers:
    ollama:
      base_url: http://localhost:11434
      completion_model: gemma3:4b
      embedding_model: nomic-embed-text
      completion_timeout_seconds: 300  # RAPTOR summaries are slow on CPU-bound Ollama
      embedding_timeout_seconds: 60    # embedding batches on cold start
    bedrock:
      region: us-east-1
      completion_model: anthropic.claude-3-haiku-20240307-v1:0
      embedding_model: amazon.titan-embed-text-v2:0
    anthropic:
      api_key: ${ANTHROPIC_API_KEY}
      completion_model: claude-sonnet-4-6
```

Two optional security settings are added under `server`:

- **`server.api_key`** — optional static bearer token. When set, all endpoints except `/api/health` require an `Authorization: Bearer <key>` header. Keep it empty for localhost-only use.
- **`server.enable_debug_endpoints`** — gates `/api/test/complete` and `/api/test/embed`. Defaults to off; keep it off on any exposed build.

Any value of the form `${ENV_VAR}` is resolved from the environment at load time, so secrets like API keys stay out of the file. The SQLite database at `database.path` (`balaur.db` by default) is created automatically on first run and is gitignored.

## Tech Stack

- **Go** — standard library `net/http`, no web framework
- **SQLite** — via [mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) (CGO)
- **Ollama** — local LLM for completions and embeddings
- **Planned:** AWS Bedrock and Anthropic provider support

## Roadmap

- [x] Phase 1: LLM Middleware (provider-agnostic interface, Ollama client)
- [x] Phase 2: Storage Layer 
- [x] Phase 3: STIX Ingestion + Knowledge Graph
- [x] Phase 4: Markdown Ingestion + RAPTOR Tree
      (semantic chunker, 3-worker concurrent embedder, k-means clustering,
       LLM cluster summarization, optional API-key auth, path-traversal guards)
- [ ] Phase 5: Retrieval and Query Pipeline
- [ ] Phase 6: Feedback and metrics
- [ ] Phase 7: Web UI (D3.js graph visualization)
- [ ] Phase 8: Evaluation Harness

## Known Limitations

- Markdown chunks are not linked to knowledge graph entities — KG-RAG reaches unstructured content only via vector similarity, not graph traversal. This will be addressed in Phase 5 planning.
- No TLS termination is built in — front the service with a terminating proxy before exposing it beyond localhost.
- The SQLite driver requires CGO at build time (`mattn/go-sqlite3`).

## License

Licensed under the [Apache License 2.0](LICENSE).
