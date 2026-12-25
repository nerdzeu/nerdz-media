nerdz-media
===========

The media host of NERDZ. Logged-in users upload images and videos. The service strips their
metadata, converts them to web formats (WebP, WebM) and stores them in a Cloudflare R2 bucket.
The bucket is served by its custom domain, `i.nerdz.eu`, through Cloudflare's cache: a file is
read from R2 once, then served by the CDN.

The original is never stored: it lives in a temporary file while it is converted.

## What is stored

| Upload | Stored | Also |
|---|---|---|
| JPEG, HEIC, AVIF, lossy WebP | WebP, quality 90 | thumbnail |
| PNG, GIF (animated too), lossless WebP | WebP, **lossless** | thumbnail (first frame) |
| Profile picture (any image) | WebP, quality 85: the central square at 64, 128 and 256 px | |
| MP4, MOV, WebM, MKV, AVI | WebM: VP9 (CRF 32) and Opus 96k | poster frame, thumbnail |

- **No metadata survives.** Images: no EXIF, XMP, IPTC or ICC profile (`vips … keep=none`). The
  orientation is applied to the pixels, and the colours are converted to sRGB first. Videos: no
  global or stream metadata, chapters, subtitles or data streams (location, dates, device).
- **Images** are at most 4096 px a side (only shrunk). **Videos** are at most 1920 px a side,
  60 fps and 60 seconds. HDR (iPhone HLG, PQ) is tone-mapped to SDR.
- **Limits**: images 20 MB and 50 megapixels, videos 100 MB and 60 s; 100 uploads or 1 GB a user
  in 24 hours. All of them are in the configuration.
- **Objects**, all immutable (`Cache-Control: public, max-age=31536000, immutable`):
  - image: `<id>.webp`, `<id>.thumb.webp`
  - profile picture: `<id>.64.webp`, `<id>.128.webp`, `<id>.256.webp`
  - video: `<id>.webm`, `<id>.poster.webp`, `<id>.thumb.webp`

  The ids are 7 random letters and digits (62⁷, about 3.5 trillion).

## API

The API is on `api.nerdz.eu` (nginx sends `/v1/media` here). It answers in the envelope of nerdz-api:
`{data, message, humanMessage, status, success}`. Every request needs an access token of
nerdz-api, `Authorization: Bearer <token>`, with the scope `media:write` (`media:read` is
enough to read), or `base:write` (`base:read`): base is every scope, as in nerdz-api. The website issues its own tokens to its logged-in users, as it does for the
notifications.

| | | |
|---|---|---|
| `POST /v1/media` | upload: the body is the file, or the part `file` of a `multipart/form-data` | image: `201`, ready; video: `202`, processing |
| `GET /v1/media?n=20&older=<id>` | the user's files, newest first; `older` is the last id of the previous page | |
| `GET /v1/media/<id>` | a file of the user: poll it until a video is `ready` (or `failed`) | |
| `DELETE /v1/media/<id>` | deletes the file, its objects and their copies in the cache | |
| `PUT /v1/media/avatar` | sets the user's profile picture: an image, sent as in `POST /v1/media` | the previous one is deleted |
| `DELETE /v1/media/avatar` | removes it: the default one is shown | |
| `PUT /v1/media/reactions/<name>` | adds a custom reaction for everyone: an image, animated or not, at most 8 MB, sent as in `POST /v1/media` | `201`; `403` below 1000 comments; `409`: the name is taken |
| `DELETE /v1/media/reactions/<name>` | deletes it, if it is the user's: it leaves the messages too | |
| `GET /v1/media/health` | no token: the database is reachable | |

A file:

```json
{
  "id": "aB3xK9q", "type": "video", "status": "ready",
  "url": "https://i.nerdz.eu/aB3xK9q.webm",
  "poster": "https://i.nerdz.eu/aB3xK9q.poster.webp",
  "thumbnail": "https://i.nerdz.eu/aB3xK9q.thumb.webp",
  "mime": "video/webm", "size": 2345678, "width": 1080, "height": 1920, "duration": 12.4,
  "created_at": "2026-12-21T14:00:00Z"
}
```

A profile picture (`url` is the largest size; `default`: the user removed theirs):

```json
{
  "default": false, "url": "https://i.nerdz.eu/aB3xK9q.256.webp",
  "sizes": {
    "64": "https://i.nerdz.eu/aB3xK9q.64.webp",
    "128": "https://i.nerdz.eu/aB3xK9q.128.webp",
    "256": "https://i.nerdz.eu/aB3xK9q.256.webp"
  }
}
```

The service writes in `users.avatar` which picture a user has, and the website and nerdz-api read it: an
id, `avatar` (removed: the default picture, `avatar.<side>.webp`, that the service puts in the bucket at
start), or empty (never set here: the one of Gravatar). The column comes from nerdz-api
(`db/migrations/012_avatars.sql`): run that before deploying this version. The profile pictures are not in
the list of the user's files.

A custom reaction (at most 128 pixels a side; `still` is its first frame):

```json
{
  "name": "party_cat", "url": "https://i.nerdz.eu/aB3xK9q.webp",
  "still": "https://i.nerdz.eu/aB3xK9q.thumb.webp", "width": 128, "height": 96
}
```

The reactions are in `reaction_images`, a table of nerdz-api (`db/migrations/013_reactions.sql`: run that
before deploying this version), that the website and nerdz-api read. The basic set is in
[reactions/](reactions/README.md), and the service puts it in the bucket at start; the users with
1000 comments (`reaction_upload_missing`, in the same migration) upload the custom ones, at most 50 each.
An administrator removes one by deleting its row: the hourly sweep deletes the files. The custom
reactions are not in the list of the user's files.

Only the owner sees and deletes a file. A file of another user is `404`.

## How it runs

- One Go binary, with no cgo. Each conversion runs the tools, `vips` and `ffmpeg`, as a process of
  its own, with a timeout. Files are recognized by their bytes, never by their name or
  Content-Type. vips runs with `VIPS_BLOCK_UNTRUSTED`. ffmpeg reads only local files of the
  accepted formats.
- Images are converted during the request, a few at a time (`ImageWorkers`). Videos go to a queue
  (`VideoQueue`, `VideoWorkers`): VP9 runs at about real time on 4 threads.
- The `media` table (`db/migrations/001_media.sql`) is created at start, if it is missing.
  Tokens are checked the way nerdz-api checks them, in `oauth2_access`.
- Once an hour, the service deletes the files of the users who no longer exist, the ones of the
  reactions no longer listed, and the uploads that failed more than a day ago.

## Configuration

A JSON file, named by `CONF_FILE` (`/conf/config.json` in the image): see `confSample.json` and
`config.go`. What it needs on Cloudflare:

- an R2 bucket, with `i.nerdz.eu` as its custom domain, and an R2 token with Object Read & Write
  on it (`R2AccessKeyID`, `R2SecretAccessKey`);
- a token with Zone → Cache Purge on the zone (`CloudflareAPIToken`, `CloudflareZoneID`), so
  that a deleted file leaves the cache;
- for `i.nerdz.eu`, a cache rule that makes everything eligible for cache, keeps the TTL of the
  origin and does not cache 404s, plus Smart Tiered Cache on the zone.

## Development

```sh
ci/check.sh            # hadolint, shellcheck, trivy config
ci/test.sh -count=1    # go test, with a postgres and the tools of the image, in Docker
ci/lint.sh             # golangci-lint (bugs, security, complexity) and govulncheck

docker build -t nerdz-media-local . && ci/image-test.sh nerdz-media-local   # the image, end to end
ci/scan.sh nerdz-media-local                                                # trivy
```

A tag `vX.Y.Z` builds, tests, scans and pushes `nerdzeu/nerdz-media:X.Y.Z` to Docker Hub
(`.github/workflows/release.yml`).
