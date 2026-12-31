SHELL := /usr/bin/env bash
COMPOSE ?= docker compose
IMAGE ?= ghcr.io/cainiaocome/docker-browser:latest
GO ?= go

.PHONY: help up down restart destroy pull logs ps build push test test-integration

help:
	@printf '%s\n' \
		'docker-browser — self-hosted Chromium sandbox for AI agents' \
		'' \
		'Usage:' \
		'  make up        Pull the latest image and start the service' \
		'  make down      Stop and remove the service container' \
		'  make restart   Pull and recreate the service container' \
		'  make destroy   Stop and remove the container, network, and data volume' \
		'  make pull      Pull the configured image' \
		'  make logs      Follow service logs' \
		'  make ps        Show service status' \
		'  make build     Build the image locally (maintainers only)' \
		'  make push      Push the locally built image' \
		'  make test      Run go vet, Go tests, and shell syntax checks' \
		'  make test-integration  Run the Docker end-to-end test suite' \
		'' \
		'Optional environment:' \
		'  BROWSER_ADMIN_TOKEN, BROWSER_TICKET_SECRET, BROWSER_PORT,' \
		'  BROWSER_BIND_HOST, BROWSER_DATA_VOLUME, BROWSER_IMAGE' \
		'  Put them in .env (see .env.example) or export them in your shell.'

up: pull
	$(COMPOSE) up -d

down:
	$(COMPOSE) down --remove-orphans

restart: pull
	$(COMPOSE) up -d --force-recreate --remove-orphans

destroy:
	$(COMPOSE) down -v --remove-orphans

pull:
	$(COMPOSE) pull

logs:
	$(COMPOSE) logs -f --tail=200

ps:
	$(COMPOSE) ps

build:
	docker build -t $(IMAGE) .

push: build
	docker push $(IMAGE)

test:
	$(GO) vet ./...
	bash -n scripts/*.sh
	$(GO) test ./...

test-integration:
	RUN_INTEGRATION_TESTS=1 $(GO) test -v ./src/internal/integration
