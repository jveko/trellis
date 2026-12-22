#!/usr/bin/env bash
# Smoke-test a built Trellis image in a hardened single container.
# Usage: bash scripts/docker-smoke.sh [image]
# Environment:
#   IMAGE       default image when no argument is given (trellis:local)
#   SMOKE_PORT  fixed host port to publish (default: pick a free port)
set -euo pipefail

image="${1:-${IMAGE:-trellis:local}}"
container=""
volume=""
tmpdir=""

cleanup() {
  local rc=$?
  if [[ -n "${container}" ]]; then
    if (( rc != 0 )); then
      echo "--- docker logs ${container} ---" >&2
      docker logs --tail 200 "${container}" >&2 || true
    fi
    docker rm -f "${container}" >/dev/null 2>&1 || true
  fi
  if [[ -n "${volume}" ]]; then
    docker volume rm -f "${volume}" >/dev/null 2>&1 || true
  fi
  if [[ -n "${tmpdir}" ]]; then
    rm -rf "${tmpdir}" || true
  fi
  exit "${rc}"
}
trap cleanup EXIT

fail() {
  echo "docker-smoke: $*" >&2
  exit 1
}

for cmd in docker curl python3; do
  command -v "${cmd}" >/dev/null 2>&1 || fail "required command not found: ${cmd}"
done

docker image inspect "${image}" >/dev/null 2>&1 || fail "image not found: ${image}"

# The final image must run as non-root and ship a built-in healthcheck.
user="$(docker image inspect --format '{{.Config.User}}' "${image}")"
case "${user}" in
  nonroot | nonroot:nonroot | 65532 | 65532:65532) ;;
  *) fail "image user is '${user}', want non-root (nonroot:nonroot / 65532)" ;;
esac

healthcheck_cmd="$(docker image inspect --format '{{if .Config.Healthcheck}}{{.Config.Healthcheck.Test}}{{else}}MISSING{{end}}' "${image}")"
[[ "${healthcheck_cmd}" != "MISSING" ]] || fail "image has no HEALTHCHECK configured"

if [[ -n "${SMOKE_PORT:-}" ]]; then
  host_port="${SMOKE_PORT}"
else
  host_port="$(python3 - <<'PY'
import socket

with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
fi
[[ "${host_port}" =~ ^[0-9]+$ ]] || fail "invalid host port: ${host_port}"

tmpdir="$(mktemp -d)"
suffix="$$-$(date +%s)"
container="trellis-smoke-${suffix}"
volume="trellis-smoke-data-${suffix}"
base_url="http://127.0.0.1:${host_port}"

# A named volume verifies the image's /data ownership; tmpfs /tmp plus a
# read-only root filesystem matches the documented production hardening.
docker volume create "${volume}" >/dev/null
docker run -d --name "${container}" \
  -p "127.0.0.1:${host_port}:8080" \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v "${volume}:/data" \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --env TRELLIS_LOG_FORMAT=json \
  "${image}" >/dev/null

fetch_200() {
  local url="$1" dest="$2" code
  code="$(curl -sS --max-time 5 -o "${dest}" -w '%{http_code}' "${url}" 2>/dev/null)" || return 1
  [[ "${code}" == "200" ]]
}

ready=0
for _ in $(seq 1 40); do
  state="$(docker inspect --format '{{.State.Status}}' "${container}" 2>/dev/null || echo missing)"
  [[ "${state}" == "running" ]] || fail "container stopped before becoming ready (state=${state})"
  if fetch_200 "${base_url}/healthz" "${tmpdir}/healthz.json"; then
    ready=1
    break
  fi
  sleep 0.5
done
(( ready == 1 )) || fail "/healthz did not return 200 within 20s"

if ! printf '%s' "$(cat "${tmpdir}/healthz.json")" | python3 -c '
import json
import sys

data = json.load(sys.stdin)
if data.get("status") != "ok":
    raise SystemExit(f"unexpected /healthz payload: {data!r}")
'; then
  fail "/healthz payload did not report status=ok"
fi

fetch_200 "${base_url}/v1/health" "${tmpdir}/v1-health.json" || fail "/v1/health did not return 200"

provider_count="$(python3 -c '
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    data = json.load(handle)
healthy = data.get("healthy")
if not isinstance(healthy, bool):
    raise SystemExit(f"/v1/health healthy is not boolean: {healthy!r}")
providers = data.get("providers")
if not isinstance(providers, list) or not providers:
    raise SystemExit("/v1/health providers is empty or not a list")
for provider in providers:
    if not isinstance(provider, dict) or not provider.get("name") or not provider.get("status"):
        raise SystemExit(f"/v1/health provider has unexpected shape: {provider!r}")
print(len(providers))
' "${tmpdir}/v1-health.json")" || fail "/v1/health payload validation failed"

fetch_200 "${base_url}/" "${tmpdir}/index.html" || fail "/ did not return 200"
grep -q 'id="root"' "${tmpdir}/index.html" || fail "console shell is missing its root mount"
asset_path="$(grep -o 'src="/assets/[^"]*\.js"' "${tmpdir}/index.html" | head -1 | cut -d'"' -f2)"
[[ -n "${asset_path}" ]] || fail "console shell references no JavaScript asset"
fetch_200 "${base_url}${asset_path}" "${tmpdir}/app.js" || fail "${asset_path} did not return 200"
[[ -s "${tmpdir}/app.js" ]] || fail "${asset_path} returned an empty body"

[[ "$(docker inspect --format '{{.State.Running}}' "${container}")" == "true" ]] || fail "container is no longer running"

# The image healthcheck runs on a 30s interval; wait for Docker to record it.
health=""
deadline=$((SECONDS + 60))
while (( SECONDS < deadline )); do
  health="$(docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "${container}" 2>/dev/null || echo unknown)"
  case "${health}" in
    healthy) break ;;
    unhealthy) fail "container health status is unhealthy" ;;
  esac
  sleep 1
done
[[ "${health}" == "healthy" ]] || fail "container health did not become healthy within 60s (status=${health})"

size_bytes="$(docker image inspect --format '{{.Size}}' "${image}")"
size_mb="$(python3 -c 'import sys; print(f"{int(sys.argv[1]) / 1e6:.1f}")' "${size_bytes}")"

echo "docker-smoke: OK image=${image} size=${size_bytes} bytes (${size_mb} MB) port=${host_port} health=${health} providers=${provider_count}"
