#!/usr/bin/env bash
set -euo pipefail

arch=${1:?expected amd64 or arm64}
image="smtp2graph:$arch"
platform="linux/$arch"
tmp=$(mktemp -d)
network="smtp2graph-${tmp##*/}"
cleanup() {
  for id in "${relay:-}" "${mock:-}"; do
    if [[ -n "$id" ]]; then
      docker logs "$id" || true
      docker rm -f "$id" >/dev/null || true
    fi
  done
  docker network rm "$network" >/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

docker run --rm --platform "$platform" "$image" --version | grep -F "linux/$arch"
[[ $(docker image inspect --format '{{.Config.User}}' "$image") == 65532:65532 ]]

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=login.microsoftonline.com \
  -addext 'subjectAltName=DNS:login.microsoftonline.com,DNS:graph.microsoft.com' \
  -keyout "$tmp/key" -out "$tmp/cert"
chmod 644 "$tmp/cert"
docker network create --internal "$network" >/dev/null
mock=$(docker run -d --network "$network" --network-alias login.microsoftonline.com \
  --network-alias graph.microsoft.com -v "$tmp:/tls:ro" -v "$PWD/.github/smoke:/test:ro" \
  python:3.13-slim sleep 120)
relay=$(docker run -d --platform "$platform" --network "$network" --network-alias relay \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -v "$tmp/cert:/test.pem:ro" -e SSL_CERT_FILE=/test.pem \
  -e ENTRA_CLIENT_ID=test-client -e ENTRA_CLIENT_SECRET=dummy \
  -e ENTRA_TENANT_ID=11111111-1111-1111-1111-111111111111 \
  -e SENDER_EMAIL=from@example.test -e SENDER_PASSWORD=password "$image")

# Check the production roots separately from the temporary test certificate.
docker cp "$relay:/etc/ssl/certs/ca-certificates.crt" "$tmp/roots.pem"
docker exec "$mock" python /test/relay.py
docker stop -t 10 "$relay" >/dev/null
[[ $(docker inspect --format '{{.State.ExitCode}}' "$relay") == 0 ]]
