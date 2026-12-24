#!/usr/bin/env bash
# The test of a built image, before the release pushes it: the image, as nerdzeu/docker runs
# it, with a postgres and an S3 (versitygw, standing in for R2). An image and a video are
# uploaded, stored, listed and deleted through the API. Also runnable locally:
#
#   docker build -t nerdz-media-local . && ci/image-test.sh nerdz-media-local
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
image=${1:?usage: ci/image-test.sh IMAGE}

PG_IMAGE=postgres:18.7-trixie
S3_IMAGE=versity/versitygw:v1.12.0@sha256:6c597c8e9f7aa4ea25ebc1c414349949d1b385a08eac84705e1ec2a876bb8158

step() { printf '\n\033[1;32m==> %s\033[0m\n' "$*"; }
fail() { echo "FAIL: $*"; docker logs "$id-media" 2>&1 | tail -30 || true; exit 1; }

id=nerdz-media-it-$$
tmp=$(mktemp -d)
cleanup() {
    docker rm -f "$id-media" "$id-pg" "$id-s3" >/dev/null 2>&1 || true
    docker network rm "$id" >/dev/null 2>&1 || true
    # the files of the containers belong to their users
    docker run --rm -v "$tmp:/t" --entrypoint sh "$image" -c 'rm -rf /t/* 2>/dev/null' >/dev/null 2>&1 || true
    rm -rf "$tmp" 2>/dev/null || true
}
trap cleanup EXIT
mkdir -p "$tmp/gw/nerdz-media" "$tmp/conf" "$tmp/files"
chmod -R 777 "$tmp"

step "postgres, S3, $image"
docker network create "$id" >/dev/null
docker run -d --name "$id-pg" --network "$id" -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=nerdz "$PG_IMAGE" >/dev/null
docker run -d --name "$id-s3" --network "$id" -v "$tmp/gw:/gw" "$S3_IMAGE" \
    --access ci-key --secret ci-secret --port :7070 posix /gw >/dev/null
for _ in $(seq 60); do
    docker exec "$id-pg" pg_isready -U postgres -d nerdz -q 2>/dev/null && break
    sleep 1
done
sleep 2 # pg_isready answers during the init too
docker exec -i "$id-pg" psql -q -v ON_ERROR_STOP=1 -U postgres -d nerdz <<'SQL'
CREATE TABLE users (counter bigint PRIMARY KEY, avatar varchar(16) NOT NULL DEFAULT '');
CREATE TABLE oauth2_clients (id bigint PRIMARY KEY);
CREATE TABLE oauth2_access (id bigserial PRIMARY KEY, client_id bigint NOT NULL, access_token text NOT NULL,
    created_at timestamp without time zone DEFAULT timezone('utc'::text, now()) NOT NULL,
    expires_in bigint NOT NULL, scope text NOT NULL, user_id bigint NOT NULL);
-- as 013_reactions.sql of nerdz-api
CREATE TABLE reaction_images (name varchar(32) NOT NULL UNIQUE, media varchar(48) NOT NULL UNIQUE,
    "from" bigint REFERENCES users(counter) ON DELETE CASCADE, width integer NOT NULL, height integer NOT NULL);
CREATE FUNCTION reaction_upload_missing(me bigint) RETURNS bigint LANGUAGE sql AS 'SELECT 0::bigint';
INSERT INTO users VALUES (1);
INSERT INTO oauth2_clients VALUES (1);
INSERT INTO oauth2_access (client_id, access_token, expires_in, scope, user_id) VALUES (1, 'ci-token', 3600, 'media:write', 1);
SQL

cat > "$tmp/conf/config.json" <<JSON
{
    "DbUsername": "postgres", "DbPassword": "postgres", "DbName": "nerdz", "DbHost": "$id-pg", "DbPort": 5432,
    "R2Endpoint": "http://$id-s3:7070", "R2AccessKeyID": "ci-key", "R2SecretAccessKey": "ci-secret",
    "R2Bucket": "nerdz-media", "R2Region": "us-east-1", "PublicURL": "https://i.example", "VideoThreads": 2
}
JSON
docker run -d --name "$id-media" --network "$id" -p 127.0.0.1::8080 -v "$tmp/conf:/conf:ro" "$image" >/dev/null
port=$(docker port "$id-media" 8080/tcp | head -n1 | sed 's/.*://')
api=http://127.0.0.1:$port/v1/media

step "health"
for _ in $(seq 30); do
    curl -sf "$api/health" >/dev/null && break
    sleep 1
done
health=$(docker exec "$id-media" wget -q -O - http://127.0.0.1:8080/v1/media/health) || fail "the HEALTHCHECK command"
[[ $(jq -r .success <<< "$health") == true ]] || fail "health: $health"
echo ok

# the files to upload, made by the tools of the image
docker run --rm -v "$tmp/files:/f" --entrypoint sh "$image" -c '
    ffmpeg -nostdin -loglevel error -y -f lavfi -i testsrc2=s=640x480 -frames:v 1 -metadata Artist=secret /f/photo.jpg &&
    ffmpeg -nostdin -loglevel error -y -f lavfi -i testsrc2=s=320x240:r=25 -f lavfi -i sine -t 2 \
        -c:v mpeg4 -c:a aac -metadata location=+45.4642+009.1900/ /f/clip.mp4'

upload() { # file -> response
    curl -s -H "Authorization: Bearer ci-token" -F "file=@$1" "$api"
}
stored() { # key: exists in the bucket
    [[ -s $tmp/gw/nerdz-media/$1 ]]
}

step "upload an image"
r=$(upload "$tmp/files/photo.jpg")
[[ $(jq -r .status <<< "$r") == 201 ]] || fail "image upload: $r"
img=$(jq -r .data.id <<< "$r")
[[ $(jq -r .data.url <<< "$r") == "https://i.example/$img.webp" ]] || fail "image url: $r"
for k in "$img.webp" "$img.thumb.webp"; do
    stored "$k" || fail "image: $k not in the bucket"
done
[[ $(head -c 12 "$tmp/gw/nerdz-media/$img.webp" | tail -c 4) == WEBP ]] || fail "image: not a WebP"
echo ok

step "upload a video, wait for it"
r=$(upload "$tmp/files/clip.mp4")
[[ $(jq -r .status <<< "$r") == 202 ]] || fail "video upload: $r"
vid=$(jq -r .data.id <<< "$r")
for _ in $(seq 120); do
    r=$(curl -s -H "Authorization: Bearer ci-token" "$api/$vid")
    [[ $(jq -r .data.status <<< "$r") != processing ]] && break
    sleep 1
done
[[ $(jq -r .data.status <<< "$r") == ready ]] || fail "video: $r"
for k in "$vid.webm" "$vid.poster.webp" "$vid.thumb.webp"; do
    stored "$k" || fail "video: $k not in the bucket"
done
grep -q 45.4642 "$tmp/gw/nerdz-media/$vid.webm" && fail "video: the location is still in the file"
echo ok

step "profile picture: set, remove"
r=$(curl -s -X PUT -H "Authorization: Bearer ci-token" --data-binary "@$tmp/files/photo.jpg" "$api/avatar")
url=$(jq -r '.data.sizes["64"]' <<< "$r")
[[ $url == https://i.example/*.64.webp ]] || fail "avatar: $r"
stored "${url##*/}" || fail "avatar: ${url##*/} not in the bucket"
r=$(curl -s -X DELETE -H "Authorization: Bearer ci-token" "$api/avatar")
[[ $(jq -r .data.url <<< "$r") == https://i.example/avatar.256.webp ]] || fail "avatar removed: $r"
stored "${url##*/}" && fail "avatar removed: ${url##*/} still in the bucket"
echo ok

step "reaction: upload, delete"
r=$(curl -s -X PUT -H "Authorization: Bearer ci-token" --data-binary "@$tmp/files/photo.jpg" "$api/reactions/ci_test")
url=$(jq -r .data.url <<< "$r")
[[ $url == https://i.example/*.webp ]] || fail "reaction: $r"
stored "${url##*/}" || fail "reaction: ${url##*/} not in the bucket"
r=$(curl -s -X DELETE -H "Authorization: Bearer ci-token" "$api/reactions/ci_test")
[[ $(jq -r .status <<< "$r") == 200 ]] || fail "reaction deleted: $r"
stored "${url##*/}" && fail "reaction deleted: ${url##*/} still in the bucket"
echo ok

step "list, delete"
r=$(curl -s -H "Authorization: Bearer ci-token" "$api")
[[ $(jq -r '.data | map(.id) | join(" ")' <<< "$r") == "$vid $img" ]] || fail "list: $r"
for m in "$img" "$vid"; do
    r=$(curl -s -X DELETE -H "Authorization: Bearer ci-token" "$api/$m")
    [[ $(jq -r .status <<< "$r") == 200 ]] || fail "delete: $r"
done
# versitygw keeps its own files there, hidden; the default profile picture and the basic reactions stay
basic=$(cd reactions && echo avatar.128.webp avatar.256.webp avatar.64.webp *.webp)
[[ $(cd "$tmp/gw/nerdz-media" && echo *) == "$basic" ]] || fail "delete: left in the bucket: $(ls "$tmp/gw/nerdz-media")"
[[ $(curl -s -o /dev/null -w '%{http_code}' "$api") == 401 ]] || fail "no token: not 401"
echo ok
