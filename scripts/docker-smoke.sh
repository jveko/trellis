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
auth_container=""
auth_volume=""
tmpdir=""

cleanup() {
  local rc=$?
  if (( rc != 0 )); then
    if [[ -n "${container}" ]]; then
      echo "--- docker logs ${container} ---" >&2
      docker logs --tail 200 "${container}" >&2 || true
    fi
    if [[ -n "${auth_container}" ]]; then
      echo "--- docker logs ${auth_container} ---" >&2
      docker logs --tail 200 "${auth_container}" >&2 || true
    fi
  fi
  for c in "${container}" "${auth_container}"; do
    if [[ -n "${c}" ]]; then
      docker rm -f "${c}" >/dev/null 2>&1 || true
    fi
  done
  for v in "${volume}" "${auth_volume}"; do
    if [[ -n "${v}" ]]; then
      docker volume rm -f "${v}" >/dev/null 2>&1 || true
    fi
  done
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

free_port() {
  python3 - <<'PY'
import socket

with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
}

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

# Auth/bootstrap scenario: a second temp volume and container with required
# auth and an env bootstrap admin token.
auth_port="$(free_port)"
[[ "${auth_port}" =~ ^[0-9]+$ ]] || fail "invalid auth host port: ${auth_port}"
auth_base_url="http://127.0.0.1:${auth_port}"
admin_token="$(python3 - <<'PY'
import base64
import os

token = "tok-" + base64.urlsafe_b64encode(os.urandom(32)).decode("ascii").rstrip("=")
print(token)
PY
)"
[[ "${admin_token}" =~ ^tok-[A-Za-z0-9_-]{43}$ ]] || fail "generated admin token has unexpected format"

auth_container="trellis-smoke-auth-${suffix}"
auth_volume="trellis-smoke-auth-data-${suffix}"
docker volume create "${auth_volume}" >/dev/null
docker run -d --name "${auth_container}" \
  -p "127.0.0.1:${auth_port}:8080" \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  -v "${auth_volume}:/data" \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --env TRELLIS_LOG_FORMAT=json \
  --env TRELLIS_REQUIRE_AUTH=true \
  --env TRELLIS_ADMIN_TOKEN="${admin_token}" \
  "${image}" >/dev/null

ready=0
for _ in $(seq 1 40); do
  state="$(docker inspect --format '{{.State.Status}}' "${auth_container}" 2>/dev/null || echo missing)"
  [[ "${state}" == "running" ]] || fail "auth container stopped before becoming ready (state=${state})"
  if fetch_200 "${auth_base_url}/healthz" "${tmpdir}/auth-healthz.json"; then
    ready=1
    break
  fi
  sleep 0.5
done
(( ready == 1 )) || fail "auth container /healthz did not return 200 within 20s"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-unauth.json" -w '%{http_code}' "${auth_base_url}/v1/health" 2>/dev/null || echo 000)"
[[ "${code}" == "401" ]] || fail "unauthenticated /v1/health returned ${code}, want 401"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-admin-health.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${admin_token}" "${auth_base_url}/v1/health" 2>/dev/null || echo 000)"
[[ "${code}" == "200" ]] || fail "admin-token /v1/health returned ${code}, want 200"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-create-token.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${admin_token}" \
  -H 'Content-Type: application/json' \
  -d '{"name":"smoke-standard"}' \
  "${auth_base_url}/v1/tokens" 2>/dev/null || echo 000)"
[[ "${code}" == "201" ]] || fail "POST /v1/tokens returned ${code}, want 201"
standard_token="$(python3 -c '
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    data = json.load(handle)
token = data.get("token")
if not isinstance(token, str) or not token.startswith("tok-"):
    raise SystemExit(f"POST /v1/tokens did not return a plaintext token: {data!r}")
print(token)
' "${tmpdir}/auth-create-token.json")" || fail "POST /v1/tokens response validation failed"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-standard-health.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${standard_token}" "${auth_base_url}/v1/health" 2>/dev/null || echo 000)"
[[ "${code}" == "200" ]] || fail "standard-token /v1/health returned ${code}, want 200"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-stats.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${admin_token}" "${auth_base_url}/v1/stats?since=24h" 2>/dev/null || echo 000)"
[[ "${code}" == "200" ]] || fail "admin-token /v1/stats returned ${code}, want 200"

code="$(curl -sS --max-time 5 -o "${tmpdir}/auth-errors.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${admin_token}" "${auth_base_url}/v1/errors?since=24h&limit=20" 2>/dev/null || echo 000)"
[[ "${code}" == "200" ]] || fail "admin-token /v1/errors returned ${code}, want 200"

fetch_200 "${auth_base_url}/" "${tmpdir}/auth-index.html" || fail "auth console shell / did not return 200"
grep -q 'id="root"' "${tmpdir}/auth-index.html" || fail "auth console shell is missing its root mount"

[[ "$(docker inspect --format '{{.State.Running}}' "${auth_container}")" == "true" ]] || fail "auth container is no longer running"

size_bytes="$(docker image inspect --format '{{.Size}}' "${image}")"
size_mb="$(python3 -c 'import sys; print(f"{int(sys.argv[1]) / 1e6:.1f}")' "${size_bytes}")"

echo "docker-smoke: OK image=${image} size=${size_bytes} bytes (${size_mb} MB) port=${host_port} auth_port=${auth_port} health=${health} providers=${provider_count}"
