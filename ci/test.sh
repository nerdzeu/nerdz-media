#!/usr/bin/env bash
# The tests, in Docker: a postgres for the database, and the Go of the image with the tools
# of the image (vips, ffmpeg: the same Alpine). Also runnable locally. Arguments go to go test.
#
#   ci/test.sh -count=1 -v
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

step() { printf '\n\033[1;32m==> %s\033[0m\n' "$*"; }

PG_IMAGE=postgres:18.7-trixie
id=nerdz-media-test-$$
cleanup() { docker rm -f "$id-pg" >/dev/null 2>&1 || true; docker network rm "$id" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker network create "$id" >/dev/null
docker run -d --rm --name "$id-pg" --network "$id" -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=nerdz_test "$PG_IMAGE" >/dev/null
for _ in $(seq 60); do
    docker exec "$id-pg" pg_isready -U postgres -d nerdz_test -q 2>/dev/null && break
    sleep 1
done

step "the Go and the tools of the image (Dockerfile, target tools)"
docker build -q --target tools -t "$id" . >/dev/null
trap 'cleanup; docker rmi -f "$id" >/dev/null 2>&1 || true' EXIT

step "go test"
cache=${GO_CACHE_DIR:-${XDG_CACHE_HOME:-$HOME/.cache}/nerdz-media-go}
mkdir -p "$cache"
docker run --rm --network "$id" -v "$PWD:/src" -v "$cache:/cache" -w /src \
    -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e GOTOOLCHAIN=local -e VIPS_BLOCK_UNTRUSTED=1 \
    -e MEDIA_TEST_DSN="host=$id-pg user=postgres password=postgres dbname=nerdz_test sslmode=disable" \
    -u "$(id -u):$(id -g)" "$id" go test "$@" ./...
