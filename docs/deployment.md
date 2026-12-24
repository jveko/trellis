# Deployment

Trellis deploys as a single self-contained container. This guide covers the image, hardened
runtime, configuration, backups, upgrades, and troubleshooting. No Compose stack, sidecar,
external database, cache, reverse-proxy container, Kubernetes manifest, or systemd unit is
required.

Related references: [configuration.md](configuration.md) for every environment variable,
[api.md](api.md) for HTTP endpoints and admin calls, [errors.md](errors.md) for error codes,
[mcp.md](mcp.md) for the MCP server, and [architecture.md](architecture.md) for the internals.

## Single-container architecture

- **One static binary** at `/usr/local/bin/trellis`, built with `CGO_ENABLED=0` and running on
  `gcr.io/distroless/static-debian12:nonroot` (non-root uid/gid `65532`, CA certificates,
  timezone data, no shell, no package manager, no curl/wget).
- **Embedded SQLite** via pure-Go `modernc.org/sqlite` at `/data/trellis.db` (plus SQLite WAL/SHM
  files in `/data`). Provider keys, client API tokens, health/breaker snapshots, and request
  telemetry all live in this database.
- **Outbound HTTPS only** to configured search/extraction providers. The container listens on
  plain HTTP at `:8080` (`TRELLIS_ADDR`).
- **State is the `/data` volume.** Everything else, including the root filesystem, can be
  read-only. Mount a writable `/data` volume owned by `65532:65532`; mount a small tmpfs at
  `/tmp`.
- **Run one container per deployment.** SQLite uses one writer connection, and caches, health
  snapshots, and research pagination snapshots are in-process. Sharing one SQLite volume between
  multiple replicas or horizontally scaling one deployment is not supported. To scale out, run
  independent instances with independent `/data` volumes (for example, sharded by tenant),
  accepting that keys, tokens, and stats are per-instance.
- **Graceful shutdown** via `STOPSIGNAL SIGTERM`; provider state is flushed to SQLite before exit
  (`TRELLIS_SHUTDOWN_TIMEOUT`, default `5s`).

## Image builds

The repository `Dockerfile` is a multi-stage BuildKit build:

- **Web builder:** `node:24.22.2-bookworm-slim` on `$BUILDPLATFORM`, with BuildKit npm and Vite
  cache mounts. It installs `web/` dependencies from `web/package-lock.json`, then runs
  `npm run build`. The committed `internal/webui/dist` is excluded from the Docker build
  context, so every image embeds console assets built from the checked-out source.
- **Go builder:** `golang:1.27.5-bookworm` on `$BUILDPLATFORM`, with BuildKit cache mounts for
  `/go/pkg/mod` and the Go build cache.
- `go mod download` runs in its own layer before source is copied. Only `cmd` and `internal`
  are copied into the Go stage, so frontend-only edits reuse the Go source layer.
- The freshly built `internal/webui/dist` is copied from the web stage before `go build`,
  feeding `//go:embed all:dist`. Only `./cmd/trellis` is built; `trellisctl` and
  `trellis-eval` are not shipped in the image. Go's default `-pgo=auto` picks up
  `cmd/trellis/default.pgo` automatically (the `Dockerfile` passes no `-pgo` flag).
- The server image sets `ENTRYPOINT ["/usr/local/bin/trellis"]` with no `CMD`: the container
  serves with no arguments, and `TRELLIS_ADDR` (env only; there is no `serve` subcommand or
  `-addr` flag) controls the listen address. `trellis healthcheck`, `trellis mcp-stdio`,
  `trellis version`, and `trellis help` remain available as arguments to the entrypoint.
- Linker metadata is injected from `VERSION`, `COMMIT`, and `BUILD_DATE`; `trellis version`
  prints them.
- **Final stage:** distroless static nonroot, pinned by tag and digest in the `Dockerfile`.
  Update the digest deliberately after reviewing base-image changes. No Node runtime or build
  toolchain ships in the final image.

### Local build

```bash
docker build \
  --build-arg VERSION=dev \
  --build-arg COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)" \
  --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t trellis:local .
```

The image is small, but its exact size depends on the architecture, toolchain, and build cache.
Measure your own build instead of relying on a fixed number:

```bash
docker image inspect --format '{{.Size}} bytes' trellis:local
docker run --rm trellis:local version
```

### Multi-arch build

```bash
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=1.2.3 \
  --build-arg COMMIT="$(git rev-parse HEAD)" \
  --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t ghcr.io/jveko/trellis:1.2.3 \
  --push .
```

Local single-architecture builds can be loaded with `--load` instead of pushing. The Docker
workflow builds `linux/amd64` and `linux/arm64` for pushes and tags and publishes to GHCR; pull
requests build `linux/amd64` locally and smoke-test it without pushing.

### Published images and tags

`.github/workflows/docker.yml` publishes images to `ghcr.io/jveko/trellis`:

- `latest` on the default branch
- semantic versions such as `1.2.3` and `1.2` for `v*` tags
- `sha-<commit>` immutable commit tags and branch/PR tags

For production, pin the image by digest rather than relying on a mutable tag:

```bash
docker pull ghcr.io/jveko/trellis@sha256:<digest>
# resolve a tag's current digest with:
docker buildx imagetools inspect ghcr.io/jveko/trellis:latest
```

Use the digest in `docker run` so restarts and redeployments are deterministic. The same
pinning principle applies to the distroless base image in the `Dockerfile`.

### Image security and size properties

- Distroless non-root runtime; no shell, package manager, curl, or wget, which removes common
  post-exploitation tooling.
- Static binary; no dynamic loader dependency. `netgo,osusergo` tags avoid libc/NSS
  dependencies.
- Built-in `HEALTHCHECK` using the binary itself: `/usr/local/bin/trellis healthcheck`.
- Runs with a read-only root filesystem when paired with a writable `/data` volume and tmpfs
  `/tmp`.
- Build arguments carry only version metadata. Never pass secrets as build arguments or bake
  `.env` files into images (`.dockerignore` excludes `.env*`).

## Run the container

Create the data volume once, prepare an env file, and start one container:

```bash
cp .env.example .env   # edit provider keys and optional settings
chmod 600 .env

docker volume create trellis-data

docker run -d --name trellis \
  --restart unless-stopped \
  -p 8080:8080 \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v trellis-data:/data \
  --env-file .env \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  ghcr.io/jveko/trellis:latest
```

Notes:

- `--env-file .env` loads provider keys, `TRELLIS_ADMIN_TOKEN` (or
  `TRELLIS_ADMIN_TOKEN_FILE`), and other `TRELLIS_*` settings. Omit it if you have no settings
  to pass, or use `-e KEY=value` for individual values. The container serves with no command
  arguments; `serve` is not a subcommand.
- `--read-only` with `/tmp` tmpfs and the `/data` volume is the supported hardened layout. Set
  `TRELLIS_DB_PATH=:memory:` only for intentional ephemeral runs; it loses keys, tokens, stats,
  and health state on restart.
- Publish only to a local/private interface when a host reverse proxy terminates TLS, for
  example `-p 127.0.0.1:8080:8080`. The container speaks plain HTTP; TLS termination and public
  ingress are the host's responsibility, not another container in this deployment.
- **Reverse proxy / CDN 5xx pass-through:** Trellis returns provider failures as JSON `502
  provider_error` envelopes with `X-Request-ID`; it does not emit HTML error pages. Cloudflare
  has been observed replacing origin `502` JSON responses with its own HTML 502 page, hiding the
  JSON envelope and request ID. If Cloudflare (or another edge) fronts Trellis, configure it to
  pass through origin 5xx responses unchanged, or test provider-error JSON through the edge
  before relying on it.
- To change environment variables, recreate the container (`docker rm -f trellis`, then
  `docker run ...`). `docker restart` does not reload `--env-file` contents.
- Set `TRELLIS_LOG_FORMAT=json` in `.env` for structured JSON logs on stderr; view with
  `docker logs -f trellis`. Adjust verbosity with `TRELLIS_LOG_LEVEL`. Failed or degraded HTTP
  requests and MCP tool calls emit one structured `slog` line with `request_id`, status,
  latency, error code/message, provider attribution, and provider failure details (panics
  include a stack trace); provider retry/cooldown/circuit events and fallback attempts log at
  debug/warn. Use `TRELLIS_LOG_LEVEL=debug` for per-attempt diagnostics.
- For historical failed/degraded requests with stored messages and provider details, open the
  console's admin-only **Request errors** and **Stats** views, or query the stopped `/data`
  volume offline as described under [Configuration and secrets](#configuration-and-secrets).

### Health and readiness

The image defines:

```dockerfile
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/trellis", "healthcheck"]
```

`trellis healthcheck` performs `GET /healthz` (default `http://127.0.0.1:8080/healthz`, 3s
timeout), honors `TRELLIS_HEALTHCHECK_URL`, and exits non-zero on any non-200 response.

```bash
curl -fsS http://localhost:8080/healthz
curl -fsS http://localhost:8080/v1/health
docker inspect --format '{{.State.Health.Status}}' trellis
docker inspect --format '{{json .State.Health}}' trellis
```

- `/healthz` and `/live` are public liveness endpoints.
- `/v1/health` reports the `healthy` boolean and the full provider list (9 providers: `epochal`,
  `exa`, `firecrawl`, `parallel`, `tavily`, `you`, `arxiv`, `jina`, `native`) with per-provider
  status. Providers without keys show `not_configured`; search returns `503 no_providers` until
  a search provider is configured. Liveness (`/healthz`) remains `200` regardless of provider
  configuration.
- If you change `TRELLIS_ADDR`, also set `TRELLIS_HEALTHCHECK_URL` to the matching loopback URL
  so the image healthcheck continues to work; keep the container port mapping aligned.
- Docker marks a failing container `unhealthy` but does not restart it automatically. Monitor
  the health status (or `/v1/health` for provider readiness) with your host tooling;
  `--restart unless-stopped` only restarts containers that exit.

### Resource limits and extra hardening

The image already runs as non-root with no added Linux capabilities. Add host-level limits and
further hardening as appropriate for the workload:

```bash
docker run -d --name trellis \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --memory 512m \
  --cpus 1 \
  --pids-limit 128 \
  --stop-timeout 15 \
  -p 127.0.0.1:8080:8080 \
  -v trellis-data:/data \
  --env-file .env \
  ghcr.io/jveko/trellis:latest
```

Use the same volume, env file, and published port as the main run command. `--stop-timeout 15`
gives the graceful shutdown path (default 5s) time to flush state and close SQLite before
SIGKILL.

## Configuration and secrets

The server reads configuration from environment variables once at startup and does not load
`.env` files itself; the env file is a convenience for `docker run --env-file`. See
[configuration.md](configuration.md) for the full variable reference, quotas, and defaults, and
[api.md](api.md) for the admin endpoints named below.

- **Provider keys and settings:** use `--env-file .env` or `-e`. `.env` is excluded from git
  and from the Docker build context; keep it `0600` on the host. Never put secrets in the image,
  build args, or image labels. `TRELLIS_<NAME>_API_KEY` (and optional
  `TRELLIS_<NAME>_API_KEYS`) seed SQLite on startup; see
  [configuration.md](configuration.md) for precedence and pooling rules.
- **Admin bootstrap (env-first):** set exactly one of:

  - `TRELLIS_ADMIN_TOKEN` — the token value in the environment. Fine for local use, but visible
    via `docker inspect` / the container's environment.
  - `TRELLIS_ADMIN_TOKEN_FILE` — path to a file containing the token; the file is read at
    startup and whitespace-trimmed. Prefer this with a mounted secret (for example a read-only
    `/run/secrets/...` bind mount or Docker secret), so the raw token never appears in
    container inspect or the env file.

  Token format: `tok-` followed by base64url (unpadded) of exactly 32 random bytes — 47
  characters total (`tok-` + 43 chars). Generate one with:

  ```bash
  python3 -c 'import base64,os; print("tok-"+base64.urlsafe_b64encode(os.urandom(32)).decode().rstrip("="))'
  ```

  The env token is **declarative**: on every boot Trellis ensures it exists as an active admin
  token with `source:"env"`. Changing the token disables the previous env-managed admin.
  Unsetting the variable/file disables env-managed admins only when another active admin
  remains; Trellis never removes the last active admin. Env-managed tokens cannot be disabled
  or deleted through the console/admin API (`409 env_managed_token`); change or remove the env
  var/file and restart. Tokens created in the console/API have source `managed`.

- **Console unlock and token/key management:** after the container is healthy, open
  `http://localhost:8080/` (or your HTTPS ingress), click Unlock, and paste the admin token.
  The console manages provider keys and client tokens live (`/v1/keys`, `/v1/tokens`),
  including create with one-time reveal, enable/disable, revoke, and a rotation helper for the
  current non-env token. Managed mutations take effect on the next request: the auth cache is
  invalidated and key pools are reconciled immediately. Env-managed tokens are read-only in the
  UI, and env-sourced keys can be disabled but not deleted. The admin API always requires an
  active admin token even when `TRELLIS_REQUIRE_AUTH=false`; the container speaks plain HTTP,
  so use admin tokens only over HTTPS.
- **Required auth:** enable `TRELLIS_REQUIRE_AUTH=true` in `.env` and recreate the container,
  then create a `standard` token in the console for clients. `/healthz` and `/live` remain
  public, and `/v1/me` identifies an optional token. See [configuration.md](configuration.md)
  for token quotas and source semantics.
- **Stats and Request errors views:** the console's **Stats** and **Request errors** views are
  admin-only. They call `GET /v1/stats` and `GET /v1/errors`; both endpoints require an active
  admin token even when `TRELLIS_REQUIRE_AUTH=false`. Request shapes and filters are documented
  in [api.md](api.md).
- **Token hygiene:** use the env-managed admin token only for console and admin API actions.
  Mint `standard` managed tokens in the console or via `POST /v1/tokens` for agents and API
  consumers rather than sharing the admin token. Per-token limits are optional: `0` falls back
  to `TRELLIS_TOKEN_RPM` or `TRELLIS_TOKEN_DAILY_LIMIT`, and a server default of `0` means
  unlimited. Managed tokens can be revoked or rotated independently without a restart.
- **Optional offline `trellisctl`:** administrative CLI operations live in a separate
  `trellisctl` binary (`providers`, `keys`, `tokens`, `stats`, `errors`, `version`, `help`),
  built by `bash scripts/build-release.sh` or `go build -o bin/trellisctl ./cmd/trellisctl`
  (and published by GoReleaser), and **not shipped in the server image**. Run it from the host
  (or a release binary / separate admin container) against the same SQLite file with the
  server stopped:

  ```bash
  # Example: run against a host bind mount; stop the trellis container first.
  docker stop trellis
  TRELLIS_DB_PATH=/srv/trellis/data/trellis.db ./bin/trellisctl errors --since 24h
  TRELLIS_DB_PATH=/srv/trellis/data/trellis.db ./bin/trellisctl stats --since 24h
  docker start trellis
  ```

  `trellisctl` opens SQLite directly and SQLite is single-writer: running it against an
  actively serving `/data` volume (or two instances at once) risks lock errors and stale state.
  Existing-token enable/disable/remove changes apply after a server restart or token-cache TTL;
  a newly added token works on first presentation. `trellisctl` uses `TRELLIS_DB_PATH` (point
  it at the host path backing `/data/trellis.db`; inside the image the path is
  `/data/trellis.db`). Prefer the console/admin API for live changes; keep `trellisctl` for
  offline recovery or inspection.
- **Pagination secret:** `TRELLIS_CURSOR_SECRET` authenticates short research cursor tokens.
  Cursor state and page snapshots remain process-local memory (120s TTL) and are lost on restart,
  so cursors cannot be continued across restarts or processes even with a stable secret. When
  unset, a random per-process secret is generated.
- **Ports:** `TRELLIS_ADDR` controls the listen address inside the container (default `:8080`);
  update `-p` mapping and `TRELLIS_HEALTHCHECK_URL` if you change it.
- **No CLI helpers via the image:** the final image contains only `/usr/local/bin/trellis`
  (server, `healthcheck`, `mcp-stdio`, `version`, `help`). Use the console/admin API or
  `trellisctl` from the host.

## Backup and restore

SQLite uses WAL mode. Stop the container before copying or archiving `/data` so the database is
consistent and provider state is flushed on graceful shutdown. A host bind mount makes backups
straightforward on both Linux and Docker Desktop; named volumes also work on Linux hosts where
the volume mountpoint is reachable.

### Recommended: host bind mount

```bash
sudo mkdir -p /srv/trellis/data /srv/backups
sudo chown 65532:65532 /srv/trellis/data

docker run -d --name trellis \
  --restart unless-stopped \
  -p 8080:8080 \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v /srv/trellis/data:/data \
  --env-file .env \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  ghcr.io/jveko/trellis:latest
```

Backup:

```bash
docker stop trellis
sudo tar -C /srv/trellis/data -czf "/srv/backups/trellis-$(date -u +%Y%m%dT%H%M%SZ).tar.gz" .
docker start trellis
```

Restore:

```bash
docker stop trellis
sudo rm -rf /srv/trellis/data/*
sudo tar -C /srv/trellis/data -xzf /srv/backups/trellis-YYYYMMDDTHHMMSSZ.tar.gz
sudo chown -R 65532:65532 /srv/trellis/data
docker start trellis
```

### Named volume

On a Linux host, find the volume's mountpoint and archive it while the container is stopped:

```bash
docker stop trellis
mountpoint="$(docker volume inspect -f '{{.Mountpoint}}' trellis-data)"
sudo tar -C "${mountpoint}" -czf "/srv/backups/trellis-$(date -u +%Y%m%dT%H%M%SZ).tar.gz" .
docker start trellis
```

Restore by extracting into the empty stopped-volume mountpoint and restoring ownership:

```bash
docker stop trellis
mountpoint="$(docker volume inspect -f '{{.Mountpoint}}' trellis-data)"
sudo find "${mountpoint}" -mindepth 1 -delete
sudo tar -C "${mountpoint}" -xzf /srv/backups/trellis-YYYYMMDDTHHMMSSZ.tar.gz
sudo chown -R 65532:65532 "${mountpoint}"
docker start trellis
```

On Docker Desktop, named-volume mountpoints live inside the VM and are not directly reachable
from the host; prefer a host bind mount (or use a host directory shared with Docker) for
portable backups. Never copy an actively written SQLite database plus WAL files; always stop
the container first, and ensure only one container uses the volume at a time.

## Upgrades and rollback

1. Back up `/data` while the container is stopped (see above).
2. Pull the new image by digest.
3. Remove the old container (not the volume) and start a new container with the same `/data`
   volume, env file, and hardening flags.
4. Watch startup logs and `docker inspect --format '{{.State.Health.Status}}' trellis`.

```bash
docker pull ghcr.io/jveko/trellis@sha256:<new-digest>
docker stop trellis
docker rm trellis

docker run -d --name trellis \
  --restart unless-stopped \
  -p 8080:8080 \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v trellis-data:/data \
  --env-file .env \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  ghcr.io/jveko/trellis@sha256:<new-digest>

docker inspect --format '{{.State.Health.Status}}' trellis
```

Schema migrations run automatically when the database is opened. Rolling back to an older
image across a schema migration requires restoring the pre-upgrade `/data` backup first; an
older binary should not be assumed to understand a newer schema. Because the data volume is
unchanged by container replacement, keep a known-good digest for rollback and always take a
fresh backup before upgrading.

## Troubleshooting

### Permission errors or SQLite cannot open `/data/trellis.db`

- The container runs as uid/gid `65532`. For a bind mount, `chown -R 65532:65532
  /srv/trellis/data`. For a named volume, ensure it was created from this image's `/data`
  directory (owned by `65532:65532`) and fix ownership on the Linux host mountpoint if needed.
- Do not override the image user with a different UID; the database directory must be writable
  by `65532`.
- If `/data` is not mounted writable, startup fails under `--read-only`. Mount a volume at
  `/data` or explicitly opt into `TRELLIS_DB_PATH=:memory:` for an ephemeral run.

### Container fails under a read-only root filesystem

- Include `--tmpfs /tmp:rw,noexec,nosuid,size=16m`; Go/SQLite temporary files need a writable
  `/tmp`.
- Keep `/data` writable via a volume. Root filesystem read-only plus tmpfs `/tmp` is the
  intended hardening layout.

### Healthcheck is failing or stays `starting`/`unhealthy`

- Inspect `docker logs trellis` and `docker inspect --format '{{json .State.Health}}' trellis`.
  Docker logs include healthcheck failure output.
- Verify `TRELLIS_ADDR` matches the healthcheck target. The default healthcheck probes
  `http://127.0.0.1:8080/healthz`; set `TRELLIS_HEALTHCHECK_URL` when changing the port.
- Allow the 10s start period before treating initial `starting` as a failure.
- The image has no shell and ships only the `trellis` binary (no `trellisctl`). Use
  `docker logs`, the console's Stats/Request errors views, or `docker run --rm ...
  /usr/local/bin/trellis version` (or `healthcheck`) rather than `docker exec ... sh`; for
  offline queries against the stopped volume, run `trellisctl` from the host.

### Provider requests fail or hang

- The container needs outbound HTTPS (TCP 443) and DNS. Verify host egress, firewall rules,
  and any corporate proxy configuration.
- Extract and map reject literal private/loopback/link-local/unspecified/multicast IPs and
  `localhost`/`*.localhost` targets before provider calls unless
  `TRELLIS_ALLOW_PRIVATE_IPS=true`; native extraction still performs DNS/dial private-address
  and domain-allowlist checks. Enable the setting only deliberately.
- Use `TRELLIS_<NAME>_BASE_URL` to point at an internal gateway. Distroless includes the
  standard CA bundle (`SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt`); if an internal CA is
  required, mount a read-only CA file and set `SSL_CERT_FILE` to that path.
- Check `/v1/health` for per-provider `healthy`, circuit, key, and last-error details; keys and
  error bodies are redacted. See [errors.md](errors.md) for error codes.
- Provider authentication failures cool a single key; 429 and credit-exhaustion responses
  rotate to the next ready key in the pool. Use the console's Providers view to inspect
  per-key state; see [configuration.md](configuration.md) for pool behavior.

### Database is locked or requests log errors after scaling

- Run exactly one container per SQLite volume. Do not mount the same volume into multiple
  running containers; horizontal scaling requires independent instances and volumes.
- Ensure the volume has free disk space; `request_log` retention is controlled by
  `TRELLIS_REQUEST_LOG_RETENTION` and `TRELLIS_REQUEST_LOG_MAX_ROWS`.
- Inspect recent failures in the console's admin-only **Request errors** view (`GET
  /v1/errors`, filter by status/code/path/tool/provider) and **Stats** view (`GET /v1/stats`),
  or with `docker logs trellis` for live structured failure lines. For offline inspection,
  stop the container and run `trellisctl errors --since 24h` from the host against the
  `/data/trellis.db` path; use `-status 5xx`, `-code provider_error`, `-tool search`, or
  `-provider tavily` to narrow. See [api.md](api.md) for endpoint details.
- Stop the container before backup or container replacement to avoid stale WAL/SHM files.

### Smoke test locally

Before deploying, run the image smoke test. It creates a temporary named `/data` volume,
starts the container with a read-only root filesystem, tmpfs `/tmp`, dropped capabilities,
and `no-new-privileges`, then verifies `/healthz`, `/v1/health` (9 providers plus boolean
`healthy`), the console shell/assets, and the container's `healthy` inspection status. It then
starts a second temporary volume/container with `TRELLIS_REQUIRE_AUTH=true` and a generated
`TRELLIS_ADMIN_TOKEN` to verify unauthenticated `401`, admin-token `200`, standard-token
creation and auth, admin-only `/v1/stats` and `/v1/errors` (`200`), and the console shell:

```bash
bash scripts/docker-smoke.sh trellis:local
# or a specific image:
bash scripts/docker-smoke.sh ghcr.io/jveko/trellis:latest
# optional fixed host port:
SMOKE_PORT=18080 bash scripts/docker-smoke.sh trellis:local
```

The script cleans up its container and temporary volume on exit and prints `docker logs` if
any assertion fails. CI runs the same script against the `trellis:ci` build and PR images.
