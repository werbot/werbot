.PHONY: build test lint dev-db proto sqlc web e2e e2e-kind e2e-network e2e-sso e2e-audit e2e-vault test-s3lock e2e-cluster e2e-sshd e2e-databases redteam redteam-go redteam-sso redteam-kube load fuzz bench-hot site release-check release-snapshot deps api-breaking sdk-apidiff compat e2e-upgrade tenancy test-app

VERSION ?= dev
GORELEASER ?= go run github.com/goreleaser/goreleaser/v2@v2.20.0
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)

LDFLAGS := -X github.com/werbot/werbot/internal/platform/version.Version=$(VERSION) -X github.com/werbot/werbot/internal/platform/version.Commit=$(COMMIT) -X github.com/werbot/werbot/internal/platform/version.BuildDate=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)

build: web
	go build -ldflags "$(LDFLAGS)" -o bin/werbot ./cmd/werbot
	go build -ldflags "$(LDFLAGS)" -o bin/werbot-server ./cmd/werbot-server

# internal/app alone runs longer than go test's default limit of 10 minutes
test:
	go test -count=1 -timeout 45m ./...

# internal/app takes more than 20 minutes on one runner: APP_SHARD=i/n runs only
# the tests of shard i of n (scripts/test-shard.sh), without it all of them.
APP_SHARD ?=

test-app:
	sh scripts/test-shard.sh "$(APP_SHARD)" ./internal/app/ -count=1 -timeout 40m -skip '^TestExecDecisionP99$$'

lint:
	golangci-lint run ./...

# the retry of every image pull: a stand pulls what it lacks before it starts, see scripts/pull.sh
PULL = sh scripts/pull.sh

dev-db:
	$(PULL) docker compose -f deploy/docker-compose.test.yaml pull
	docker compose -f deploy/docker-compose.test.yaml up -d --wait

proto:
	go tool -modfile=tools/go.mod buf lint && go tool -modfile=tools/go.mod buf generate

sqlc:
	go tool -modfile=tools/go.mod sqlc generate

# buf breaking against the last v1.* tag reachable from HEAD; before the first one, against origin/main.
API_BASE ?= $(shell git describe --tags --abbrev=0 --match 'v1.*' 2>/dev/null)
api-breaking:
	go tool -modfile=tools/go.mod buf breaking --against '.git#$(if $(API_BASE),tag=$(API_BASE),branch=origin/main)'

# sdk v1 compatibility (docs/sdk.md#compatibility) against the newest v1.* tag whose docs/sdk.md says "Status: v1 (frozen)".
# apidiff: the golang.org/x/exp commit of 2026-11-09 (the version go.sum already has).
APIDIFF_VERSION ?= v0.0.0-20261109185158-a52e3aef5920
APIDIFF ?= go run golang.org/x/exp/cmd/apidiff@$(APIDIFF_VERSION)
sdk-apidiff:
	APIDIFF='$(APIDIFF)' scripts/sdk-apidiff.sh

web:
	cd web && bun install --frozen-lockfile && VITE_WERBOT_VERSION=$(VERSION) bun run build

e2e: build
	docker compose -f deploy/docker-compose.test.yaml exec -T testdb psql -U postgres -c 'DROP DATABASE IF EXISTS werbot_e2e WITH (FORCE)' -c 'CREATE DATABASE werbot_e2e'
	cd web && bunx playwright test

E2E_NETWORK = docker compose -p werbot-e2e -f deploy/e2e/docker-compose.yaml

# run.sh tears the stack down on exit; a failed `up` tears it down here;
# the first `down` clears a stack left by a killed run
e2e-network:
	$(E2E_NETWORK) --profile gateway --profile vnet down -v
	$(PULL) deploy/Dockerfile deploy/e2e/Dockerfile.vnet
	$(PULL) $(E2E_NETWORK) pull postgres target router echo dns edge
	CGO_ENABLED=0 GOOS=linux GOARCH=$$(docker version -f '{{.Server.Arch}}') go build -o deploy/e2e/.bin/echotarget ./internal/e2e/echotarget
	CGO_ENABLED=0 GOOS=linux GOARCH=$$(docker version -f '{{.Server.Arch}}') go build -o deploy/e2e/.bin/werbot ./cmd/werbot
	$(E2E_NETWORK) up -d --build --wait postgres server target router echo dns || { $(E2E_NETWORK) down -v; exit 1; }
	deploy/e2e/run.sh

KEYCLOAK = docker compose -f deploy/e2e/keycloak.yaml

# SSO tests against the Keycloak stand (needs make dev-db); the stand is
# always removed at the end
e2e-sso:
	$(KEYCLOAK) down -v --remove-orphans
	$(PULL) $(KEYCLOAK) pull
	$(KEYCLOAK) up -d --wait || { $(KEYCLOAK) down -v; exit 1; }
	go test -race -count=1 -run Keycloak -v ./internal/app/ -args -keycloak=http://127.0.0.1:18180; rc=$$?; \
	$(KEYCLOAK) down -v; exit $$rc

AUDIT_STAND = docker compose -p werbot-audit-export -f deploy/e2e/audit-export.yaml

# audit export e2e against the OTel Collector and rsyslog stand (needs make
# dev-db and free ports 14318, 16514, 26514); the stand is always removed at
# the end, its logs printed on failure
e2e-audit:
	$(AUDIT_STAND) down -v --remove-orphans
	$(PULL) deploy/e2e/audit-export/rsyslog.Dockerfile
	$(PULL) $(AUDIT_STAND) pull
	sh deploy/e2e/audit-export/gencerts.sh
	$(AUDIT_STAND) up -d --build --wait || { $(AUDIT_STAND) logs --no-color; $(AUDIT_STAND) down -v; exit 1; }
	go test -race -count=1 -run '^TestAuditExport' -v ./internal/app/ -args -audit-export=$(CURDIR)/deploy/e2e/audit-export; rc=$$?; \
	[ $$rc -eq 0 ] || $(AUDIT_STAND) logs --no-color; \
	$(AUDIT_STAND) down -v; exit $$rc

VAULT_STAND = docker compose -p werbot-vault -f deploy/e2e/vault.yaml

# Vault provider tests against the OpenBao 2.7 and Vault 2.2 stand, then the
# in-process e2e against OpenBao (needs free ports 18200, 18201 and the test
# database on 27432; the stand calls back to the tests through
# host.docker.internal); the stand is always removed at the end, its logs
# printed on failure
e2e-vault:
	$(VAULT_STAND) down -v --remove-orphans
	$(PULL) $(VAULT_STAND) pull
	$(VAULT_STAND) up -d --wait || { $(VAULT_STAND) logs --no-color; $(VAULT_STAND) down -v; exit 1; }
	go test -race -count=1 -run Integration -v ./internal/gateway/secrets/vault/ -args -openbao=http://127.0.0.1:18200 -vault=http://127.0.0.1:18201; rc=$$?; \
	go test -race -count=1 -run '^TestE2EVault' -v ./internal/app/ -args -openbao=http://127.0.0.1:18200 || rc=1; \
	[ $$rc -eq 0 ] || $(VAULT_STAND) logs --no-color; \
	$(VAULT_STAND) down -v; exit $$rc

S3LOCK_STAND = docker compose -p werbot-s3lock -f deploy/e2e/s3lock.yaml

# S3 Object Lock tests of internal/session/recstore against SeaweedFS 4.48 on
# 127.0.0.1:18333 (needs the free port); every run creates its own buckets; the
# stand is always removed with its volume, its logs printed on failure
test-s3lock:
	$(S3LOCK_STAND) down -v --remove-orphans
	$(PULL) $(S3LOCK_STAND) pull
	$(S3LOCK_STAND) up -d --wait || { $(S3LOCK_STAND) logs --no-color; $(S3LOCK_STAND) down -v; exit 1; }
	WERBOT_TEST_S3LOCK=http://127.0.0.1:18333 go test -race -count=1 -run 'S3Lock|ObjectLock' -v ./internal/session/recstore/; rc=$$?; \
	[ $$rc -eq 0 ] || $(S3LOCK_STAND) logs --no-color; \
	$(S3LOCK_STAND) down -v; exit $$rc

# connector tests against the databases stand (needs free ports 15432, 13306,
# 13307, 6380, 6381, 27018 and 9201; the mysql client matrix runs docker run);
# DB picks the databases (postgres mysql redis mongo es, default all) and only
# their services start; see deploy/e2e/databases/test.sh
DB ?=
e2e-databases:
	sh deploy/e2e/databases/test.sh $(DB)

CLUSTER_PROJECT ?= werbot-cluster
CLUSTER = docker compose -p $(CLUSTER_PROJECT) -f test/cluster/docker-compose.yaml -f test/targets/phase3.yaml --profile p3 --profile copy
CLUSTER_LOG = test/cluster/compose.log
CLUSTER_LOGS = $(CLUSTER) logs --no-color --timestamps

# the harness (test/cluster) brings the stand up; on failure the logs go to
# test/cluster/compose.log; the stand is always removed at the end;
# CLUSTER_SHARD=i/n runs only the tests of shard i of n (see scripts/shard.sh;
# the tests are listed from the sources, as go test -list starts the stand)
CLUSTER_SHARD ?=
e2e-cluster:
	$(CLUSTER) down -v --remove-orphans
	$(PULL) deploy/Dockerfile
	docker build -f deploy/Dockerfile -t werbot:cluster .
	run=$$(grep -h '^func Test[A-Za-z0-9_]*(t \*testing.T)' test/cluster/*.go | sed 's/^func \(Test[A-Za-z0-9_]*\).*/\1/' | sort | sh scripts/shard.sh $(CLUSTER_SHARD) | paste -sd'|' -); \
	if [ -n "$(CLUSTER_SHARD)" ]; then [ -n "$$run" ] || { echo "no cluster tests in shard $(CLUSTER_SHARD)"; exit 1; }; run="^($$run)\$$"; else run=; fi; \
	COMPOSE_PROJECT_NAME=$(CLUSTER_PROJECT) go test -tags cluster -count=1 -timeout 50m -v $${run:+-run "$$run"} ./test/cluster/... ; rc=$$?; \
	[ $$rc -eq 0 ] || $(CLUSTER_LOGS) > $(CLUSTER_LOG); \
	$(CLUSTER) down -v --remove-orphans; exit $$rc

# newest patch of each of the last three minors, newest first (no rc): N-1, N-2, N-3
COMPAT_MINORS ?= $(shell git tag --list 'v*' --sort=-v:refname | grep -v -- - | awk -F. '!seen[$$1"."$$2]++' | head -3)
# the server under test is one minor above N-1: N-1 is ok, N-2 deprecated, N-3 refused (without a version the server is a dev build and has no policy)
COMPAT_SERVER_VERSION ?= $(if $(COMPAT_MINORS),$(shell echo $(firstword $(COMPAT_MINORS)) | awk -F. '{sub(/^v/,"",$$1); printf "%s.%d.0", $$1, $$2+1}'))
# COMPAT_FROM=vX.Y.Z [COMPAT_RANK=1|2] runs one release; otherwise rank 2 first (it has never run against HEAD), then rank 1
COMPAT_RANK ?= 1
COMPAT_RUNS = $(strip $(if $(COMPAT_FROM),$(COMPAT_RANK):$(COMPAT_FROM),$(if $(word 2,$(COMPAT_MINORS)),2:$(word 2,$(COMPAT_MINORS))) $(if $(COMPAT_MINORS),1:$(firstword $(COMPAT_MINORS)))))
# the tag of the gateway that must be refused (N-3); only the rank 1 run gets it,
# and the test receives it as COMPAT_UNSUPPORTED, a full image reference
COMPAT_UNSUPPORTED_TAG ?= $(word 3,$(COMPAT_MINORS))
COMPAT = docker compose -p werbot-compat -f test/cluster/docker-compose.yaml -f test/targets/phase3.yaml --profile p3

# the gateways of the previous minor releases (N-1, N-2) against the server
# built from this tree (test/compat) on the cluster stand under its own
# project; compose pulls ghcr.io/werbot/werbot:<tag> (a missing image fails
# the run); the server is built as COMPAT_SERVER_VERSION, which turns its
# version policy on. Each rank runs on a fresh stand: on failure the logs go
# to test/compat/compose-<rank>.log; the stand and the extra gateway
# containers of test/compat are always removed at the end; the exit code is
# the first failure's.
compat:
	@[ -n "$(COMPAT_RUNS)" ] && [ -n "$(COMPAT_SERVER_VERSION)" ] || { echo "compat: no release tag found: fetch the tags" >&2; exit 1; }
	$(COMPAT) down -v --remove-orphans
	$(PULL) deploy/Dockerfile $(if $(COMPAT_UNSUPPORTED_TAG),ghcr.io/werbot/werbot:$(COMPAT_UNSUPPORTED_TAG))
	docker build -f deploy/Dockerfile --build-arg VERSION=$(COMPAT_SERVER_VERSION) -t werbot:cluster .
	@rc=0; for run in $(COMPAT_RUNS); do rank=$${run%%:*}; from=$${run#*:}; \
	  unsupported=; [ $$rank != 1 ] || [ -z "$(COMPAT_UNSUPPORTED_TAG)" ] || unsupported=ghcr.io/werbot/werbot:$(COMPAT_UNSUPPORTED_TAG); \
	  echo "== compat rank $$rank: gateways $$from, server $(COMPAT_SERVER_VERSION)"; \
	  COMPOSE_PROJECT_NAME=werbot-compat GATEWAY_IMAGE=ghcr.io/werbot/werbot:$$from COMPAT_FROM=$$from COMPAT_RANK=$$rank COMPAT_SERVER_VERSION=$(COMPAT_SERVER_VERSION) COMPAT_UNSUPPORTED=$$unsupported \
	    go test -tags compat -count=1 -timeout 30m -v ./test/compat/... ; r=$$?; \
	  [ $$r -eq 0 ] || GATEWAY_IMAGE=ghcr.io/werbot/werbot:$$from $(COMPAT) logs --no-color --timestamps > test/compat/compose-$$rank.log; \
	  docker rm -f werbot-compat-ctl werbot-compat-n3 >/dev/null 2>&1; $(COMPAT) down -v --remove-orphans; \
	  [ $$rc -ne 0 ] || rc=$$r; done; exit $$rc

# the newest v1.2 release: TestUpgradeSealedSecrets* move its stored secrets to the keys of the organizations
# (orglife.reseal, 00861). The upgrade test of a later release moves this pin. UPGRADE_FROM=v1.1.1 runs
# TestUpgradeFromPreviousMinor, the transition of phase 4 (org_ssh_ca -> org_ca, 00680); UPGRADE_FROM=v0.2.0
# runs the beta tests: a beta (v0.*) image has only /werbot.
UPGRADE_FROM ?= v1.2.0
UPGRADE_RUN = $(if $(filter v0.%,$(UPGRADE_FROM)),Beta,$(if $(filter v1.2.%,$(UPGRADE_FROM)),SealedSecrets,PreviousMinor))
# compose needs the stand's required variables even for logs and down; the values do not matter there
UPGRADE = WERBOT_VERSION=$(UPGRADE_FROM) GATEWAY_VERSION=$(UPGRADE_FROM) POSTGRES_PASSWORD=- WERBOT_SECRET_KEY=- docker compose -p werbot-upgrade -f deploy/docker-compose.yaml -f test/upgrade/docker-compose.override.yaml -f test/upgrade/docker-compose.reseal.yaml

# previous release or beta -> release candidate with data (test/upgrade, docs/upgrading.md): the
# candidate image is built from this tree; on failure the logs go to
# test/upgrade/compose.log; the stand is always removed at the end
e2e-upgrade:
	$(UPGRADE) down -v --remove-orphans
	$(PULL) deploy/Dockerfile test/upgrade/docker-compose.reseal.yaml
	docker build -f deploy/Dockerfile -t ghcr.io/werbot/werbot:candidate .
	$(PULL) env $(UPGRADE) pull
	UPGRADE_FROM=$(UPGRADE_FROM) go test -tags upgrade -count=1 -timeout 90m -v -run '$(UPGRADE_RUN)' ./test/upgrade/... ; rc=$$?; \
	[ $$rc -eq 0 ] || $(UPGRADE) logs --no-color --timestamps > test/upgrade/compose.log; \
	$(UPGRADE) down -v --remove-orphans; exit $$rc

# deploy/install.sh on clean Debian, Ubuntu and Rocky machines with systemd (test/install), against the server of
# this tree and a local signed repository (dist/repo) built from dist/*.deb and dist/*.rpm: make packages builds
# them when dist/ has none (CI downloads those of release-snapshot; delete dist/*.deb to build again). The server
# image is built from this tree; on failure the logs go to test/install/compose.log and
# machines.log (journals of the machines); the stand and every machine
# are always removed at the end.
.PHONY: e2e-install
INSTALL_STAND = docker compose -p werbot-install -f deploy/e2e/docker-compose.yaml -f test/install/docker-compose.override.yaml
e2e-install:
	@ls dist/*.deb dist/*.rpm >/dev/null 2>&1 || $(MAKE) packages
	$(MAKE) pkg-repo-local
	@echo "e2e-install: packages $$(cd dist && ls *.deb *.rpm | tr '\n' ' ')"
	$(PULL) deploy/Dockerfile
	docker build -f deploy/Dockerfile -t werbot-install:local .
	go test -tags install -count=1 -timeout 30m -v ./test/install/... ; rc=$$?; \
	[ $$rc -eq 0 ] || $(INSTALL_STAND) logs --no-color --timestamps > test/install/compose.log; \
	docker ps -aq --filter name=^werbot-install-m- | xargs -r docker rm -f -v >/dev/null; \
	$(INSTALL_STAND) down -v --remove-orphans; exit $$rc

REDTEAM = docker compose -p werbot-redteam -f test/cluster/docker-compose.yaml -f test/targets/phase3.yaml -f test/targets/apps.yaml --profile p3
REDTEAM_RUN ?=

# red-team scenarios (test/redteam) on the cluster stand under their own
# project; on failure the logs go to test/redteam/compose.log; the stand is
# always removed at the end
redteam-go:
	$(REDTEAM) down -v --remove-orphans
	$(PULL) deploy/Dockerfile
	docker build -f deploy/Dockerfile -t werbot:cluster .
	COMPOSE_PROJECT_NAME=werbot-redteam go test -tags redteam -count=1 -timeout 75m -v $(if $(REDTEAM_RUN),-run '$(REDTEAM_RUN)') ./test/redteam/... ; rc=$$?; \
	[ $$rc -eq 0 ] || $(REDTEAM) logs --no-color --timestamps > test/redteam/compose.log; \
	$(REDTEAM) down -v --remove-orphans; exit $$rc

SSHD = docker compose -p werbot-sshd -f test/cluster/docker-compose.yaml -f test/targets/phase3.yaml --profile p3

# OpenSSH 8, 9 and 10 targets (test/sshd) on the cluster stand under their own
# project; on failure the stand logs go to test/cluster/compose.log; the stand
# is always removed at the end (the sshd containers remove themselves)
e2e-sshd:
	$(SSHD) down -v --remove-orphans
	$(PULL) deploy/Dockerfile
	docker build -f deploy/Dockerfile -t werbot:cluster .
	COMPOSE_PROJECT_NAME=werbot-sshd go test -tags sshd -count=1 -timeout 25m -v -run TestSSHD ./test/sshd/... ; rc=$$?; \
	[ $$rc -eq 0 ] || $(SSHD) logs --no-color --timestamps > $(CLUSTER_LOG); \
	$(SSHD) down -v --remove-orphans; exit $$rc

# red-team browser scenario (web/redteam): the Keycloak stand and the built server on
# :18080 (needs make dev-db and a free port 18080); the Keycloak stand is always removed
redteam-sso: build
	docker compose -f deploy/docker-compose.test.yaml exec -T testdb psql -U postgres -c 'DROP DATABASE IF EXISTS werbot_redteam WITH (FORCE)' -c 'CREATE DATABASE werbot_redteam'
	$(KEYCLOAK) down -v --remove-orphans
	$(PULL) $(KEYCLOAK) pull
	$(KEYCLOAK) up -d --wait || { $(KEYCLOAK) down -v; exit 1; }
	cd web && bunx playwright install chromium && WERBOT_E2E_DATABASE_URL='postgres://postgres:password@localhost:27432/werbot_redteam?sslmode=disable' bunx playwright test -c playwright.redteam.config.ts; rc=$$?; \
	cd .. && $(KEYCLOAK) down -v; exit $$rc

# kind stand (linux/amd64): the kind tests of internal/app against a throwaway cluster with kubectl of every
# supported minor. The cluster stays, for make redteam-kube. Versions are at least two weeks old and the
# checksums are the published ones. The other node CI runs, with another KIND_CLUSTER:
# KIND_NODE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
KIND_VERSION ?= v0.33.0
KIND_SHA256 ?= aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
KIND_CLUSTER ?= werbot-k4
KIND_NODE ?= kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
KUBECTL_VERSIONS ?= \
	1.30.14:7ccac981ece0098284d8961973295f5124d78eab7b89ba5023f35591baa16271 \
	1.31.14:8791ec7c8966b61420d55103a5fb948de9f0ca3d7306d789734975ad9704bdb0 \
	1.32.13:db2ae479a63f3665d7f704ab18c0d4d4050144237980763221835b7305703c4c \
	1.33.13:316d712726d857c20744c57cb36aa47cfc79bc0af7e82cebf3780244b654c073 \
	1.34.13:b4bb494e9466a7a94bb851414548bc0d3e2f8da90757e6eccc3371e648648591 \
	1.35.12:8f92535a14b567adbda5b48f8192105ad42f53027d9b5f9edb869451809917e6 \
	1.36.8:ce77dd448bc306a1dee7b5913fa805b2dd1d6039340b8032b17be1b1c0c79f4d \
	1.37.4:dbb78632a3ce9f64c5dbe98bf4200d3063ef67f806745cdf95caf0e1497f4ca8
HELM_E2E_VERSION ?= v3.19.0
HELM_E2E_SHA256 ?= a7f81ce08007091b86d8bd696eb4d86b8d0f2e1b9f6c714be62f82f96a594496
e2e-kind:
	KIND_VERSION='$(KIND_VERSION)' KIND_SHA256='$(KIND_SHA256)' KIND_CLUSTER='$(KIND_CLUSTER)' KIND_NODE='$(KIND_NODE)' \
	KUBECTL_VERSIONS='$(KUBECTL_VERSIONS)' HELM_E2E_VERSION='$(HELM_E2E_VERSION)' HELM_E2E_SHA256='$(HELM_E2E_SHA256)' \
	sh deploy/e2e/kind/run.sh

# the red-team scenarios that need the cluster make e2e-kind left (redteam-go runs the other TestKube*);
# its kubeconfig is an administrator's and is gone at the end
redteam-kube: export PATH := $(CURDIR)/.cache/kind/bin:$(PATH)
redteam-kube:
	@kc=$$(mktemp) && trap 'rm -f "$$kc"' EXIT && kind get kubeconfig --internal --name $(KIND_CLUSTER) > "$$kc" && \
	WERBOT_TEST_KIND="$$kc" $(MAKE) redteam-go REDTEAM_RUN='^TestKubeKind'

redteam: redteam-go redteam-sso

LOAD_TESTS ?= L1 L2 L3 L4 L5 L6

# manual load tests (test/load), Linux only: RSS and listeners come from /proc.
# Each load test runs on a fresh stand, removed after it; the next one does not
# inherit its RSS baseline or data. The stand logs of each failed test go to
# test/cluster/compose.log before its stand is removed. Smaller run: LOAD_ARGS='-load.sessions=100 -load.duration=1m -load.instances=20 -load.resources=500'
load:
	@[ "$$(uname -s)" = Linux ] || { echo "load tests need Linux (/proc)"; exit 1; }
	$(PULL) deploy/Dockerfile
	docker build -f deploy/Dockerfile -t werbot:cluster .
	@rm -f $(CLUSTER_LOG); rc=0; for l in $(LOAD_TESTS); do \
	  $(CLUSTER) down -v --remove-orphans; \
	  COMPOSE_PROJECT_NAME=$(CLUSTER_PROJECT) go test -tags load -count=1 -timeout 2h -v -run "^Test$$l$$" ./test/load/ -args $(LOAD_ARGS) || \
	    { rc=1; echo "== $$l" >> $(CLUSTER_LOG); $(CLUSTER_LOGS) >> $(CLUSTER_LOG); }; \
	  $(CLUSTER) down -v --remove-orphans; \
	done; exit $$rc

# Short fuzz runs of the parser targets; a crasher is written under testdata/fuzz and committed.
# FUZZ_SHARD=i/n runs only the targets of shard i of n (see scripts/shard.sh).
FUZZTIME ?= 30s
FUZZ_SHARD ?=
FUZZ_TARGETS = ./internal/platform/shellclass:FuzzClassify ./internal/platform/shellclass:FuzzAnalyze ./internal/platform/sshdgram:FuzzReadFrame ./internal/tunnel:FuzzStreamFrame ./internal/gateway/pgconnector:FuzzPGMessage ./internal/platform/sqlclass/pg:FuzzSQLClass ./internal/platform/sqlclass/mysql:FuzzSQLClass ./internal/gateway/mysqlconnector:FuzzMySQLPacket ./internal/connector/mongodb:FuzzOPMSG ./internal/gateway/redisconnector:FuzzRESP ./internal/identity/oauth:FuzzCIMD ./internal/mcpremote:FuzzMCPJSONRPC ./internal/gateway/mcpconnector:FuzzMCPJSONRPC ./internal/gateway/sftpproxy:FuzzPacket ./internal/session:FuzzQuerylogChunk ./internal/audit/export:FuzzCEFEscape ./sdk/secrets:FuzzParseRef ./internal/platform/license:FuzzParse ./internal/audit/export:FuzzLEEF ./internal/relay:FuzzModeratorText ./internal/relay:FuzzRelayOpen ./internal/connector/mongodb:FuzzFilterDoc ./internal/policy:FuzzValidateApprovalCondition ./internal/orgdomain:FuzzParseTXT ./internal/orglife:FuzzExportManifest ./internal/gateway/httpproxy:FuzzCanonicalPath ./internal/connector/site/sitequery:FuzzClassify ./internal/gateway/httpproxy:FuzzMaskJSON ./internal/samlidp:FuzzAuthnRequest
fuzz:
	@for t in $$(printf '%s\n' $(FUZZ_TARGETS) | sh scripts/shard.sh $(FUZZ_SHARD)); do pkg=$${t%%:*}; fn=$${t##*:}; echo "== $$fn"; \
	  go test -run '^$$' -fuzz "^$$fn$$" -fuzztime $(FUZZTIME) $$pkg || exit 1; done

# Known vulnerabilities (govulncheck) and dependency licences (go-licenses).
LICENSES = Apache-2.0,BSD-2-Clause,BSD-3-Clause,ISC,MIT,MPL-2.0,Unlicense
# github.com/segmentio/asm v1.2.1: MIT-0 (MIT No Attribution), not recognised by go-licenses
deps:
	go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
	go run github.com/google/go-licenses/v2@v2.0.1 check ./... --allowed_licenses=$(LICENSES) --ignore github.com/werbot/werbot --ignore github.com/segmentio/asm

# Hot-path budgets (TestHotPath* of each package) against the test database
# on localhost:27432 (make dev-db); run alone, other load skews them, so the
# packages run one at a time (-p 1). HOT_RUNNER=github (the bench job of CI) takes
# the wider budgets of the tests that have one for the machines of GitHub.
HOT_PKGS ?= ./internal/gateway/pgconnector/ ./internal/platform/sqlclass/pg/ ./internal/gateway/dbproxy/ ./internal/gateway/mysqlconnector/ ./internal/platform/sqlclass/mysql/ ./internal/gateway/redisconnector/ ./internal/gateway/mongoconnector/ ./internal/gateway/esconnector/ ./internal/gateway/mcpconnector/ ./internal/gateway/ ./internal/mcpserver/ ./internal/agentic/ ./internal/relay/ ./internal/mcpremote/ ./internal/identity/ ./internal/gateway/sshconnector/ ./internal/app/ ./internal/gateway/secrets/vault/ ./internal/connector/mongodb/ ./internal/platform/dbx/ ./internal/orglife/orgkey/ ./internal/gateway/httpproxy/ ./internal/connector/site/sitequery/ ./internal/samlidp/ ./internal/gateway/kubeproxy/
bench-hot:
	HOT_BUDGET=1 go test -p 1 -count=1 -run '^TestHotPath' -v $(HOT_PKGS)

# Cross-tenant isolation of every werbot.v1 RPC (test/tenancy) against the
# test database on localhost:27432 (make dev-db).
tenancy:
	go test -count=1 -timeout 10m ./test/tenancy/...

# Chart checks (release-snapshot in CI; helm is not a dev tool, set HELM to a wrapper if it runs elsewhere):
# deploy/helm/helm-check.sh lints, renders and checks every refusal of the values. HELM_CHART points a
# mutation run at a copy of the chart.
HELM ?= helm
HELM_CHART ?= deploy/helm/werbot-gateway
.PHONY: helm-check
helm-check:
	HELM='$(HELM)' sh deploy/helm/helm-check.sh $(HELM_CHART)

# docs site (docs/site/): Starlight pages synced from docs/; SITE_REF is the git ref the links to repo files point at
SITE_REF ?= main
site:
	SITE_REF=$(SITE_REF) docs/site/sync.sh && cd docs/site && bun install --frozen-lockfile && bun --bun run build

# deb and rpm packages (nfpms of .goreleaser.yaml) of a snapshot build, into dist/: no images, SBOMs,
# archives or signatures. Like release-snapshot it needs bun for the UI (the `before` hook of goreleaser).
# PKG_CONFIG is the goreleaser config; a mutation check points it at a changed copy.
.PHONY: packages pkg-tools pkg-check pkg-repo-local
PKG_CONFIG ?= .goreleaser.yaml
packages:
	$(GORELEASER) release --config $(PKG_CONFIG) --snapshot --clean --skip=docker,sbom,archive,sign

# The checks of the packages and of the repository build run in a tool image (apt-ftparchive, createrepo_c,
# rpmsign and gpg are not on a developer machine) and, with the package scripts, only in throwaway containers.
# PKG_SRC is the directory of the package scripts and checks, PKG_REPO_SH and PKG_PUBLISH_SH the scripts under test;
# a mutation check points them at a changed copy. PKG_BASE=ubuntu:24.04 takes the tools of the runner that builds the
# published repository; the versions differ from those of Debian.
PKG_TOOLS ?= werbot-pkg-tools
PKG_BASE ?= debian:13
PKG_SRC ?= deploy/pkg
PKG_REPO_SH ?= deploy/pkg-repo.sh
PKG_PUBLISH_SH ?= deploy/pkg-publish.sh
pkg-tools:
	$(PULL) $(PKG_BASE)
	docker build -q --build-arg BASE=$(PKG_BASE) -t $(PKG_TOOLS) - < test/install/Dockerfile.repo

# Behaviour of the package scripts, the order of the upload script, then (make packages first) the content of the
# four packages in dist/.
pkg-check: pkg-tools
	@ls dist/*.deb dist/*.rpm >/dev/null 2>&1 || { echo "pkg-check: no packages in dist/: run make packages first" >&2; exit 1; }
	docker run --rm -v "$(abspath $(PKG_SRC)):/pkg:ro" $(PKG_TOOLS) sh /pkg/check-scripts.sh /pkg
	docker run --rm -v "$(abspath $(PKG_SRC)):/pkg:ro" -v "$(abspath $(PKG_PUBLISH_SH)):/pkg-publish.sh:ro" $(PKG_TOOLS) sh /pkg/check-publish.sh /pkg-publish.sh
	docker run --rm -v "$(CURDIR)/dist:/dist:ro" -v "$(abspath $(PKG_SRC)):/pkg:ro" $(PKG_TOOLS) sh /pkg/check-packages.sh /dist /pkg

# make packages first. Builds the repository from dist/*.deb and dist/*.rpm with a throwaway key into dist/repo
# (gpg.key included), checks it the way apt and rpm do and checks that tampered or wrongly signed copies are refused.
pkg-repo-local: pkg-tools
	@ls dist/*.deb dist/*.rpm >/dev/null 2>&1 || { echo "pkg-repo-local: no packages in dist/: run make packages first" >&2; exit 1; }
	docker run --rm -e OWNER=$$(id -u):$$(id -g) -v "$(CURDIR)/dist:/dist" -v "$(abspath $(PKG_SRC)):/pkg:ro" \
		-v "$(abspath $(PKG_REPO_SH)):/pkg-repo.sh:ro" $(PKG_TOOLS) sh /pkg/check-repo.sh /dist /pkg-repo.sh

release-check:
	$(GORELEASER) check

release-snapshot:
	$(GORELEASER) release --snapshot --clean --skip=sign
