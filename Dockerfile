# syntax=docker/dockerfile:1

FROM golang:1.24-bookworm AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
      -trimpath -ldflags="-s -w" \
      -o /out/docker-browser ./cmd/docker-browser

FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=en_US.UTF-8 \
    LC_ALL=en_US.UTF-8

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      chromium \
      chromium-l10n \
      curl \
      dbus-x11 \
      fontconfig \
      fonts-liberation \
      fonts-noto-cjk \
      fonts-noto-color-emoji \
      fonts-noto-core \
      libgl1-mesa-dri \
      libglapi-mesa \
      libosmesa6 \
      locales \
      mesa-utils \
      novnc \
      openbox \
      procps \
      scrot \
      socat \
      supervisor \
      tint2 \
      tzdata \
      websockify \
      x11-xserver-utils \
      x11vnc \
      xvfb \
    && printf "en_US.UTF-8 UTF-8\nzh_CN.UTF-8 UTF-8\n" > /etc/locale.gen \
    && locale-gen \
    && fc-cache -f \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /opt/docker-browser

COPY --from=build /out/docker-browser /opt/docker-browser/docker-browser
COPY scripts ./scripts
COPY runtime ./runtime

RUN chmod +x scripts/*.sh \
    && mkdir -p /data

EXPOSE 8000

LABEL org.opencontainers.image.title="docker-browser" \
      org.opencontainers.image.description="Self-hosted Chromium sandbox for AI agents with live noVNC takeover" \
      org.opencontainers.image.source="https://github.com/cainiaocome/docker-browser" \
      org.opencontainers.image.licenses="MIT"

ENTRYPOINT ["/opt/docker-browser/scripts/entrypoint.sh"]
CMD ["controller"]
