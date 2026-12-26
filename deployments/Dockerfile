# syntax=docker/dockerfile:1

# ---- Build ----
# app.css is the committed build; CI checks that it matches a fresh Tailwind run.
FROM golang:1.27-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go tool templ generate -path ./cmd/parser/web/templates/ && \
    CGO_ENABLED=0 go build -ldflags="-s -w" -o /app/idolhub ./cmd/parser

# ---- Runtime ----
FROM alpine:3.24

ARG YT_DLP_VERSION=2026.08.19

RUN apk upgrade --no-cache \
    && apk add --no-cache \
    ffmpeg \
    python3 \
    py3-pip \
    deno \
    ca-certificates \
    tzdata \
    curl \
    su-exec \
    && pip install --break-system-packages curl_cffi \
    && mkdir -p /opt/yt-dlp \
    && curl -fsSL https://github.com/yt-dlp/yt-dlp/releases/download/${YT_DLP_VERSION}/yt-dlp -o /opt/yt-dlp/yt-dlp \
    && chmod a+rx /opt/yt-dlp/yt-dlp \
    && ln -s /opt/yt-dlp/yt-dlp /usr/local/bin/yt-dlp \
    && rm -rf /var/cache/apk/*

# bgutil PO-token plugin for YouTube. The version must match the bgutil-pot image in the compose files.
ARG BGUTIL_POT_VERSION=2.0.2
RUN mkdir -p /etc/yt-dlp/plugins \
    && curl -fsSL -o /etc/yt-dlp/plugins/bgutil-ytdlp-pot-provider.zip \
      "https://github.com/Brainicism/bgutil-ytdlp-pot-provider/releases/download/${BGUTIL_POT_VERSION}/bgutil-ytdlp-pot-provider.zip"

# The app updates yt-dlp daily and needs write access to its folder; the rest of PATH stays root-owned.
RUN adduser -D -h /home/idolhub idolhub \
    && chown -R idolhub:idolhub /opt/yt-dlp

WORKDIR /app

COPY --from=builder /app/idolhub .
COPY deployments/entrypoint.sh /app/entrypoint.sh

RUN chown -R idolhub:idolhub /app && chmod +x /app/entrypoint.sh

VOLUME ["/app/downloads"]

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD curl -f http://localhost:8080/api/config || exit 1

ENTRYPOINT ["/app/entrypoint.sh"]
CMD ["./idolhub"]
