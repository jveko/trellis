# Trellis

Trellis is a single-binary Go service that aggregates web search, URL extraction, site mapping, and
multi-page research across multiple providers behind one JSON HTTP API. It also serves an MCP
endpoint over stateless Streamable HTTP and stdio, and embeds a React web console for managing keys,
tokens, request activity, and provider health.

State lives in a local SQLite database: API keys, tokens, provider snapshots, and request logs.
Providers are enabled per deployment by environment variables, and the service starts without any
keys so health checks, routing, MCP, and native extraction still work. Supported providers are
Epochal, Exa, Firecrawl, Parallel, Tavily, You.com, arXiv, Jina Reader, and a built-in keyless native
extractor; see [docs/configuration.md](docs/configuration.md) for keys, weights, and priorities.

## Features

- **Quality-first routing** — picks search strategies (`fast`, `balanced`, `deep`, `verify`, `max`)
  from intent, provider health, and strength order. Details: [docs/api.md](docs/api.md).
- **Extraction and mapping** — batch URL extraction, structured schema/prompt extraction on
  supporting providers, site mapping, a quality gate, and a keyless native fallback with SSRF
  protections plus prompt-injection warnings.
- **Research** — search, scrape, and return cited pages with deterministic cursor pagination;
  synthesis requests return `503 synthesis_unavailable`.
- **MCP server** — five tools (`search`, `extract_url`, `trellis_map`, `research`, `trellis_health`)
  over stateless Streamable HTTP at `/mcp` and over stdio via `trellis mcp-stdio`.
- **Embedded console** — React UI for admin setup, key pools, tokens, live stats, request errors,
  and provider health, served from the same binary.
- **Auth and quotas** — optional bearer-token auth, standard/admin roles, per-token RPM and daily
  limits, plus an admin API that always requires an active admin token.
- **Resilience** — per-key rotation and cooldowns, health scoring, and provider circuit breakers;
  failures fail over to other providers when possible.
- **Evaluation harness** — `trellis-eval` runs the same pipeline against stored cases to measure
  provider accuracy, latency, and routing priorities; see [docs/evaluation.md](docs/evaluation.md).

## Quick start

Requirements: Go 1.27.5. Node 24 and npm are needed only to rebuild the web console; the committed
bundle at `internal/webui/dist` lets a plain `go build` produce the full binary.

```bash
mkdir -p bin
go build -o bin/trellis ./cmd/trellis
go build -o bin/trellisctl ./cmd/trellisctl
go build -o bin/trellis-eval ./cmd/trellis-eval
```

Configuration comes only from environment variables and is read at startup; the server does not
load `.env` itself. Copy the template, edit it, and export the variables:

```bash
cp .env.example .env
# edit .env: add provider keys with TRELLIS_<NAME>_API_KEY
set -a; . ./.env; set +a
./bin/trellis
```

The server listens on `:8080` by default. Without provider keys it still starts: health checks,
MCP, and native extraction work, while search requests return `503 no_providers` until a search
provider key is configured.

To unlock the console and admin API, set an admin token. The format is `tok-` plus the base64url
(no padding) encoding of 32 random bytes:

```bash
python3 -c 'import base64,os; print("tok-"+base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("="))'
export TRELLIS_ADMIN_TOKEN=tok-...
# or set TRELLIS_ADMIN_TOKEN_FILE=/path/to/secret (not both)
```

Open the console at <http://localhost:8080> and unlock it with the admin token. Try the API:

```bash
curl http://localhost:8080/healthz
curl 'http://localhost:8080/v1/search?q=go+profile-guided+optimization&strategy=balanced'
curl -X POST http://localhost:8080/v1/extract \
  -H 'Content-Type: application/json' \
  -d '{"urls":["https://go.dev/doc/"],"formats":["markdown"]}'
curl 'http://localhost:8080/v1/route?q=compare+sqlite+and+postgres&strategy=max'
```

## Docker

The image builds the console and server from source and embeds both; configuration is passed with
an env file and state is stored in the `/data` volume.

```bash
docker build -t trellis .
docker run -d --name trellis --env-file .env \
  -p 8080:8080 -v trellis-data:/data trellis
curl -fsS http://localhost:8080/healthz
```

The container runs as a non-root user, includes a built-in `HEALTHCHECK` (`trellis healthcheck`),
and supports a read-only root filesystem with a writable `/data` mount. For hardening, backups,
upgrades, and troubleshooting, see [docs/deployment.md](docs/deployment.md).

## Configuration

Configuration is environment-only and applied at startup. Essential variables:

| Variable | Default | Purpose |
| --- | --- | --- |
| `TRELLIS_ADDR` | `:8080` | HTTP listen address |
| `TRELLIS_DB_PATH` | `trellis.db` | SQLite database path |
| `TRELLIS_ADMIN_TOKEN` | unset | Admin token value; mutually exclusive with the file variant |
| `TRELLIS_ADMIN_TOKEN_FILE` | unset | Path to a file containing the admin token |
| `TRELLIS_REQUIRE_AUTH` | `false` | Require a token on `/v1/*` and `/mcp` |
| `TRELLIS_<NAME>_API_KEY` | unset | Provider API key (e.g. `TRELLIS_TAVILY_API_KEY`) |
| `TRELLIS_<NAME>_API_KEYS` | unset | Optional comma-separated key pool for a provider |

The full variable reference, provider settings, routing knobs, storage, and auth behavior are in
[docs/configuration.md](docs/configuration.md); every variable is listed with defaults in
[.env.example](.env.example).

## API

All API routes accept and return JSON unless noted. API responses include `X-Request-ID`.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/healthz`, `/live` | Liveness probe returning `{"status":"ok"}` |
| GET | `/v1/health` | Provider health, configured status, and capabilities |
| GET | `/v1/providers` | Provider statuses without the `healthy` wrapper |
| GET | `/v1/me` | Token identity, role, admin capability, and auth mode |
| GET, POST | `/v1/route` | Explain the routing decision without running a search |
| GET, POST | `/v1/search` | Aggregate web search with strategies and provider fusion |
| GET, POST | `/v1/extract` | Batch URL extraction (Markdown/text, schema, prompt) |
| GET, POST | `/v1/research` | Multi-page research with citations and cursor pagination |
| GET, POST | `/v1/map` | Discover URLs for a site |
| POST | `/mcp` | MCP Streamable HTTP endpoint |
| GET, POST | `/v1/keys` | Admin: list provider keys or add one |
| PATCH, DELETE | `/v1/keys/{id}` | Admin: enable/disable or remove a provider key |
| GET, POST | `/v1/tokens` | Admin: list API tokens or create one |
| PATCH, DELETE | `/v1/tokens/{id}` | Admin: enable/disable or remove an API token |
| GET | `/v1/stats` | Admin: request statistics and breakdowns |
| GET | `/v1/errors` | Admin: recent request errors and provider failures |

When `TRELLIS_REQUIRE_AUTH=true`, `/v1/*` and `/mcp` require a token via `Authorization: Bearer`,
`X-API-Key`, or `X-MCP-Token`; `/healthz`, `/live`, and `/v1/me` stay open. Admin routes always
require an active admin token, even when auth is disabled. Search defaults to quality-first routing;
pass `strategy` (`fast`, `balanced`, `deep`, `verify`, `max`) or explicit providers to change it.

See [docs/api.md](docs/api.md) for request and response shapes and
[docs/errors.md](docs/errors.md) for the error envelope and codes such as `rate_limited`.

## MCP

Trellis exposes an MCP server at `/mcp` using stateless Streamable HTTP, and over stdio with
`trellis mcp-stdio`. It registers five tools: `search`, `extract_url`, `trellis_map`, `research`,
and `trellis_health`. Tool responses use the same errors, providers, and auth rules as the HTTP API.

```json
{
  "mcpServers": {
    "trellis": {
      "command": "/path/to/bin/trellis",
      "args": ["mcp-stdio"],
      "env": {
        "TRELLIS_DB_PATH": "/path/to/trellis.db",
        "TRELLIS_TAVILY_API_KEY": "..."
      }
    }
  }
}
```

For an already running server, point the client at `http://localhost:8080/mcp` with a bearer token
when auth is enabled. See [docs/mcp.md](docs/mcp.md) for tool schemas and client setup.

## Documentation

| Document | Contents |
| --- | --- |
| [docs/configuration.md](docs/configuration.md) | Environment variables, providers, auth, storage, limits |
| [docs/api.md](docs/api.md) | HTTP API reference: endpoints, requests, responses, strategies |
| [docs/mcp.md](docs/mcp.md) | MCP tools, schemas, HTTP and stdio clients |
| [docs/errors.md](docs/errors.md) | Error envelope, codes, retry behavior |
| [docs/architecture.md](docs/architecture.md) | Design overview, pipeline, and adding a provider |
| [docs/deployment.md](docs/deployment.md) | Docker deployment, hardening, backups, upgrades |
| [docs/evaluation.md](docs/evaluation.md) | Evaluation harness usage and metrics |
| [docs/performance.md](docs/performance.md) | Performance mechanisms, benchmarks, PGO |

## Development

Common checks use standard Go and Node commands:

```bash
go test -race ./...
go vet ./...
golangci-lint run ./...
test -z "$(gofmt -l . | grep -v '^web/')"
bash scripts/ci.sh               # full gate: web check/build, gofmt, vet, lint, race tests
```

Web console development runs from `web/` (Vite+ via `vp`, proxying `/v1`, `/mcp`, and `/healthz`
to `127.0.0.1:8080` on port 5173):

```bash
cd web
npm ci
npm run check        # vp check
npm run build        # typecheck + build into internal/webui/dist
npm run dev          # dev server on :5173
```

`npm run build` updates the committed console bundle in `internal/webui/dist`, so commit it with
console changes. Other developer tooling:

```bash
go test -run='^$' -bench=. -benchmem -benchtime=1s ./internal/httpapi ./internal/search
bash scripts/pgo-collect.sh      # regenerates cmd/trellis/default.pgo
go test -coverprofile=coverage.out ./... && go tool cover -html=coverage.out -o coverage.html
go run ./cmd/trellis-eval -cases benchmarks/cases.jsonl -report report.json
```

Project layout:

```text
cmd/             trellis, trellisctl, trellis-eval entrypoints
internal/        HTTP API, MCP, providers, search, extract, research, storage, web console embed
web/             React console source (TanStack Router/Query/Form)
benchmarks/      benchmark fixtures and datasets
scripts/         build-release.sh, ci.sh, docker-smoke.sh, pgo-collect.sh
docs/            documentation
Dockerfile       multi-stage image build
.env.example     configuration template
```

See [docs/architecture.md](docs/architecture.md) for the internal design and for a guide to adding
a provider.

## License

MIT — see [LICENSE](LICENSE).
