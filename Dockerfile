# syntax=docker/dockerfile:1

FROM python:3.11-slim-bookworm

ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    PIP_NO_CACHE_DIR=1 \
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

COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt

COPY app ./app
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
