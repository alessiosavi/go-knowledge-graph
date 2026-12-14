SHELL := /bin/bash
DOCKER ?= docker
ENV_FILE ?= .env

ifneq ($(words $(ENV_FILE)),1)
$(error ENV_FILE must be a single path without whitespace)
endif

COMPOSE_PROJECT :=
ifeq ($(origin PROJECT),command line)
COMPOSE_PROJECT = $(if $(strip $(PROJECT)),-p "$(PROJECT)")
endif
# Only explicit make arguments may select edge state or extra compose files.
EDGE_AUTH_PATH := deploy/edge/htpasswd
ifeq ($(origin EDGE_HTPASSWD),command line)
EDGE_AUTH_PATH := $(EDGE_HTPASSWD)
endif
EDGE_WAF_PATH := deploy/edge/waf.env
ifeq ($(origin EDGE_WAF_ENV),command line)
EDGE_WAF_PATH := $(EDGE_WAF_ENV)
endif
PASSWD_LOGIN :=
ifeq ($(origin LOGIN),command line)
PASSWD_LOGIN := $(LOGIN)
endif
PASSWD_GENERATE := 0
ifeq ($(origin GENERATE),command line)
PASSWD_GENERATE := $(GENERATE)
endif
WAF_MODE :=
ifeq ($(origin MODE),command line)
WAF_MODE := $(MODE)
endif
# Quote literal values before passing them to the shell (Make 3.81 compatible).
quote = '$(subst ','"'"',$(1))'
# The edge renders these bind-mounted files only when its container starts, and
# compose never compares mounted file contents. Their digest labels the edge
# service, so `compose up` recreates the edge exactly when one of them changes.
# Keep the list equal to the edge's bind mounts (TestComposeEdgeConfigDigest).
EDGE_CONFIG_FILES := deploy/edge/default.conf.template deploy/edge/setup.conf.template deploy/edge/15-validate-env.sh deploy/edge/modsec/REQUEST-900-EXCLUSION-RULES-BEFORE-CRS.conf deploy/edge/modsec/RESPONSE-999-EXCLUSION-RULES-AFTER-CRS.conf
# Per-file checksums (CRC, size, name) keep file boundaries: moving text from
# one file to the next changes both sizes, unlike a hash of the concatenation.
EDGE_CONFIG_DIGEST := $(shell cksum $(wildcard $(EDGE_CONFIG_FILES)) /dev/null | cksum | tr -s ' ' '-')
COMPOSE_ENV = GKG_ENV_FILE=$(call quote,$(abspath $(ENV_FILE))) EDGE_HTPASSWD=$(call quote,$(abspath $(EDGE_AUTH_PATH))) EDGE_WAF_ENV=$(call quote,$(abspath $(EDGE_WAF_PATH))) EDGE_CONFIG_DIGEST=$(call quote,$(EDGE_CONFIG_DIGEST))
COMPOSE_CMD = $(DOCKER) compose $(COMPOSE_PROJECT) --env-file "$(ENV_FILE)" -f deploy/docker-compose.yml
ifeq ($(LIGHT),1)
COMPOSE_CMD += -f deploy/compose.light.yml
endif
ifeq ($(origin COMPOSE_EXTRA),command line)
COMPOSE_CMD += $(if $(strip $(COMPOSE_EXTRA)),-f $(call quote,$(COMPOSE_EXTRA)))
endif

COMPOSE = $(COMPOSE_ENV) $(COMPOSE_CMD)

check-env:
	@test -f "$(ENV_FILE)" || { printf '%s\n' 'stack: $(ENV_FILE) not found — cp .env.example .env and set MEMGRAPH_PASSWORD'; exit 1; }

check-edge:
	@test -s $(call quote,$(abspath $(EDGE_AUTH_PATH))) || { printf '%s\n' 'stack: password file missing or empty — run make passwd LOGIN=<name>'; exit 1; }

repo-modes:
	@bash scripts/repo-modes.sh

up: check-env check-edge repo-modes
	@$(COMPOSE) up -d --build --wait --remove-orphans

build:
	@$(COMPOSE) build $(S)

up-cached: check-env check-edge repo-modes
	@$(COMPOSE) up -d --wait --no-build --pull never --remove-orphans

