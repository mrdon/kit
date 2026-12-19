# syntax=docker/dockerfile:1.6
# ^^ enables RUN --mount=type=cache for Go/npm caches.

# Frontend build stage — one npm workspace (web/) builds both the cards PWA
# (web/app/dist) and the console (web/console/dist), which the Go binary
# embeds via //go:embed. The shared chat widget lives in web/shared and is
# hoisted alongside, so there's a single install and no per-app copying.
# npm cache is mounted so repeated deploys reuse package tarballs.
FROM node:22-alpine AS frontend
WORKDIR /app/web
COPY web/package.json web/package-lock.json ./
COPY web/app/package.json ./app/
COPY web/console/package.json ./console/
COPY web/shared/package.json ./shared/
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN npm run build --workspaces --if-present

# Poster renderer stage — installs the Node deps (isolated-vm compiles
# against this image's node, which is why the runtime below is the same
# node:22-alpine base) and bundles renderer/dist.
FROM node:22-alpine AS renderer
RUN apk add --no-cache python3 make g++
WORKDIR /renderer
COPY renderer/package.json renderer/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY renderer/ ./
RUN npm run build && npm prune --omit=dev

# Whisper build stage — compiles whisper-cli and downloads the model.
# Pinned to a release tag so the layer cache is stable; bumping the tag
# is the only thing that invalidates this stage.
FROM alpine:3.19 AS whisper
ARG WHISPER_TAG=v1.8.4
RUN apk add --no-cache build-base cmake git curl
WORKDIR /src
RUN git clone --depth 1 --branch ${WHISPER_TAG} https://github.com/ggerganov/whisper.cpp .
RUN cmake -B build -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
 && cmake --build build --config Release -j --target whisper-cli
RUN curl -sSL -o /ggml-base.en.bin \
    https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.en.bin

# Build stage. GOCACHE/GOMODCACHE are cache-mounted so incremental Go
# builds don't re-download modules or recompile unchanged stdlib.
FROM golang:1.25-alpine AS builder

RUN apk add --no-cache git

WORKDIR /app

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
# Drop in the frontend bundles from the workspace build so //go:embed picks
# them up.
COPY --from=frontend /app/web/app/dist ./web/app/dist
COPY --from=frontend /app/web/console/dist ./web/console/dist

ARG VERSION=dev
ARG COMMIT=none
# DATE defaults to the build's own clock. It is the build stamp internal/fence
# compares, so an orphaned older container stands down for a newer one.
ARG DATE=

RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    DATE="${DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}" && \
    CGO_ENABLED=0 go build \
    -ldflags "-s -w -X github.com/mrdon/kit/internal/buildinfo.Version=$VERSION -X github.com/mrdon/kit/internal/buildinfo.Commit=$COMMIT -X github.com/mrdon/kit/internal/buildinfo.Date=$DATE" \
    -o /kit ./cmd/kit

# Sandbox runner binaries (linux amd64 + arm64), served by Kit at
# /runner/kit-runner so every deploy offers the runner built from the same
# commit. The release signing key never comes near this build: if
# RUNNER_RELEASE_URL is given (a GitHub release's download URL, e.g.
# https://github.com/<owner>/kit/releases/download/runner-v0.1.0), the
# signatures published there are fetched and kept only if they verify
# against the binaries built here (the build is reproducible). Otherwise
# the binaries ship unsigned: they install and run, but runners will not
# self-update to them.
ARG RUNNER_RELEASE_URL=
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    KIT_RUNNER_RELEASE_URL="$RUNNER_RELEASE_URL" ./scripts/build-runner-dist.sh /runner-dist

# Runtime stage. node:22-alpine rather than bare alpine because kit runs the
# poster renderer as a Node child process; same Node ABI as the renderer
# stage, so its compiled modules load.
FROM node:22-alpine

# ffmpeg normalizes browser uploads to 16kHz mono wav; libstdc++ is the
# whisper-cli runtime dep (whisper.cpp is C++).
RUN apk add --no-cache ca-certificates tzdata poppler-utils ffmpeg libstdc++

COPY --from=builder /kit /usr/local/bin/kit
COPY --from=builder /runner-dist /usr/local/share/kit-runner
COPY --from=whisper /src/build/bin/whisper-cli /usr/local/bin/whisper-cli
COPY --from=whisper /ggml-base.en.bin /models/ggml-base.en.bin
COPY --from=renderer /renderer/dist /renderer/dist
COPY --from=renderer /renderer/node_modules /renderer/node_modules
COPY --from=renderer /renderer/package.json /renderer/package.json

ENV WHISPER_BIN=/usr/local/bin/whisper-cli \
    WHISPER_MODEL=/models/ggml-base.en.bin \
    POSTER_RENDERER_DIR=/renderer \
    POSTER_RENDERER_CACHE_DIR=/tmp/kit-poster-renderer

EXPOSE 8488

CMD ["kit"]
