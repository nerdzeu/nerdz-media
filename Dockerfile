# nerdz-media: the Go service, with the tools it runs (vips, ffmpeg). The build and the image
# are on the same Alpine: ci/test.sh tests with the tools of this image.
FROM golang:1.27.5-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY db db
COPY avatar avatar
COPY reactions reactions
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
RUN go build -trimpath -ldflags "-s -w" -o /nerdz-media .

# the Go of the build with the tools of the image: what ci/test.sh tests with
FROM golang:1.27.5-alpine3.24 AS tools
# hadolint ignore=DL3018
RUN apk add --no-cache ffmpeg vips-tools vips-heif

FROM alpine:3.24
LABEL maintainer="Paolo Galeone <nessuno@nerdz.eu>"
# vips-heif: HEIC (iPhone) and AVIF. Not vips-magick, nor poppler, nor librsvg: no other
# loaders, the service reads only JPEG, PNG, GIF, WebP and HEIF.
# hadolint ignore=DL3017,DL3018
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates ffmpeg vips-tools vips-heif \
    && mkdir -p /tmp/nerdz-media && chown nobody:nobody /tmp/nerdz-media
COPY --from=build /nerdz-media /bin/nerdz-media
USER nobody

# VIPS_BLOCK_UNTRUSTED: vips refuses its loaders not fuzzed for untrusted input.
# CONF_FILE: the configuration (see confSample.json), mounted by nerdzeu/docker.
ENV VIPS_BLOCK_UNTRUSTED=1 \
    VIPS_CONCURRENCY=2 \
    CONF_FILE=/conf/config.json

EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/v1/media/health || exit 1
ENTRYPOINT ["/bin/nerdz-media"]
