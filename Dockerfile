FROM golang:1.26.4-bookworm AS builder

# Add Maintainer Info
LABEL maintainer="Sam Zhou <sam@mixmedia.com>"

# GOPROXY is overridable for CI.
# NOTE: the golang image is buildpack-deps based and already ships git and
# ca-certificates, so no extra apt install is needed here.
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}

# Set the Current Working Directory inside the container
WORKDIR /app

# Dependency layer: only the module files, so a source-only change reuses the
# layer that fills the module cache.
COPY go.mod go.sum ./
RUN go mod download

# Copy the source from the current directory to the Working Directory inside the container
COPY . .

# vendor/ is gitignored and excluded by .dockerignore, so it must be generated
# inside the build. It has to run AFTER the sources are copied: `go mod vendor`
# resolves imports from the main module's packages, and with only go.mod/go.sum
# present it produces an empty vendor/ which then breaks the build
# (import lookup disabled by -mod=vendor).
RUN go mod vendor \
 && CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath -ldflags="-s -w" -o wistia-s3 \
 && chmod +x wistia-s3

######## ffmpeg: minimal static build (Option C)
# The Debian ffmpeg package is 801MB, and even copying just the ldd closure of
# /usr/bin/ffmpeg still costs 517MB: libavcodec/libavfilter mark every codec and
# filter as DT_NEEDED, dragging in libass -> cairo/pango/glib -> icu and more.
# This service only ever does stream-copy remuxing to HLS, so we build a minimal
# static ffmpeg with only the demuxers/muxers/parsers/bsfs that `-c copy` needs.
# Result: two self-contained binaries, no .so, no LD_LIBRARY_PATH, no wrappers.
FROM debian:bookworm-slim AS ffmpeg-build

# Toolchain layer: kept separate so bumping FFMPEG_VERSION does not re-run apt.
RUN apt-get update && apt-get install -y --no-install-recommends \
      build-essential nasm pkg-config xz-utils ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*

ARG FFMPEG_VERSION=8.1.3
ARG FFMPEG_SHA256=7138d28c96d9d3e3af4ee3d8cad72741f8ffb40da90c1112235dea3ecd3178a3
ARG FFMPEG_URL=https://ffmpeg.org/releases

RUN curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 -o /tmp/ffmpeg.tar.xz \
      "${FFMPEG_URL}/ffmpeg-${FFMPEG_VERSION}.tar.xz" \
 && echo "${FFMPEG_SHA256}  /tmp/ffmpeg.tar.xz" | sha256sum -c - \
 && mkdir -p /src && tar -xJf /tmp/ffmpeg.tar.xz -C /src --strip-components=1

WORKDIR /src

RUN ./configure \
      --disable-everything \
      --disable-doc --disable-network --disable-autodetect --disable-debug \
      --disable-programs --enable-ffmpeg --enable-ffprobe \
      --enable-static --disable-shared --enable-small \
      --extra-ldflags="-static" \
      --enable-demuxer=mov,mpegts,hls \
      --enable-muxer=hls,segment,mpegts \
      --enable-protocol=file,pipe \
      --enable-parser=h264,aac \
      --enable-bsf=aac_adtstoasc,h264_mp4toannexb \
 && make -j"$(nproc)" ffmpeg ffprobe \
 && strip ffmpeg ffprobe

######## E2E test image: Go toolchain + the same static ffmpeg
# docker-compose.e2e.yml runs `go test ./pkg/` against the real Wistia/S3/
# DashScope APIs, and the HLS e2e tests shell out to ffmpeg/ffprobe. The stock
# golang:1.26.4-bookworm image has neither, so reuse the exact binaries from
# ffmpeg-build here instead of installing the 801MB Debian package.
# This stage intentionally keeps the Go toolchain, git and ca-certificates.
# It must stay ABOVE the runtime stage below: Docker's default build target is
# the last stage, and docker-compose.yml builds this Dockerfile with no target.
FROM golang:1.26.4-bookworm AS e2e

COPY --from=ffmpeg-build /src/ffmpeg /src/ffprobe /usr/local/bin/

WORKDIR /app

######## Start a new stage from scratch #######
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates tzdata dumb-init media-types \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -r -g 999 appgroup \
 && useradd -r -u 999 -g appgroup -m -d /home/appuser -s /usr/sbin/nologin appuser

# Static ffmpeg/ffprobe binaries (no shared libraries, no wrappers needed).
COPY --from=ffmpeg-build /src/ffmpeg /src/ffprobe /usr/local/bin/

# LGPL notice: the static build links LGPL-licensed FFmpeg, so ship the license.
COPY --from=ffmpeg-build /src/COPYING.LGPLv2.1 /usr/share/doc/ffmpeg/COPYING.LGPLv2.1

WORKDIR /app

# Copy the Pre-built binary file from the previous stage
COPY --from=builder --chown=appuser:appgroup /app/wistia-s3 .
COPY --chown=appuser:appgroup ./web/dist /app/web/dist
COPY --chown=appuser:appgroup ./webroot /app/webroot

# WORKDIR creates /app as root:root; COPY --chown only fixes the copied
# entries, so /app itself must be handed to appuser. temp.json is created here
# (not in CMD) so the command can stay in exec form and receive SIGTERM.
RUN echo '{}' > /app/temp.json \
 && chown appuser:appgroup /app /app/temp.json

USER appuser

ENV LISTEN="0.0.0.0:3031" \
 WISTIA_API_KEY="" \
 WISTIA_WORKER_LIMIT=3 \
 TEMPLATE_DIR_PATH=/app/web/dist \
 S3_KEY="" \
 S3_SECRET="" \
 S3_CLOUDFRONT_DIST_ID="" \
 S3_REGION="ap-southeast-1" \
 S3_PREFIX="wistia-backup" \
 S3_BUCKET="s3.test.mixmedia.com" \
 S3_CLOUDFRONT_DOMAIN="" \
 DASHSCOPE_API_KEY="" \
 DASHSCOPE_BASE_URL="https://dashscope-intl.aliyuncs.com" \
 DASHSCOPE_ASR_MODEL="qwen3-asr-flash-filetrans" \
 DASHSCOPE_VIDEO_MODEL="qwen3.5-omni-plus" \
 TZ="Asia/Hong_Kong" \
 LOG_LEVEL=INFO \
 LOG_FORMAT="json" \
 LOG_SOURCE="false" \
 DB_FILE_PATH=/app/wista-s3.db \
 WEBROOT=/app/webroot \
 GA_TRACKING_ID=""

EXPOSE 3031

ENTRYPOINT ["dumb-init", "--"]

CMD ["/app/wistia-s3", "-c", "/app/temp.json"]
