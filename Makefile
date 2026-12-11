.DEFAULT_GOAL := help
SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c

# .ONESHELL keeps multi-line recipes in one shell, so a `cd` on one line still
# applies on the next.
.ONESHELL:

PROJECT_ID ?= video-platform-dev
REGION     ?= us-central1
IMAGE_TAG  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
REGISTRY   ?= $(REGION)-docker.pkg.dev/$(PROJECT_ID)/video-platform

GO_MODULES  := ./pkg/... ./upload-service/... ./transcode-service/... ./engagement-service/... ./feed-service/...
GO_SERVICES := upload-service transcode-service engagement-service feed-service
JVM_SERVICES := identity-service video-service
NODE_SERVICES := api-gateway notification-service
PY_SERVICES := recommendation-service search-service
# Directories, not service names: the Beam pipeline is not under services/ but
# has the same toolchain and the same reason to be tested.
PY_PACKAGES := services/recommendation-service services/search-service pipelines/watch-events

##@ Help

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nVideo Platform\n\nUsage:\n  make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

##@ Setup

.PHONY: bootstrap
bootstrap: ## Install toolchains and dependencies for every service
	@echo "==> Go workspace"
	(cd services && go mod download all)
	@echo "==> Node services"
	for svc in $(NODE_SERVICES); do (cd services/$$svc && npm ci --no-audit --no-fund); done
	@echo "==> Web"
	(cd web && npm ci --no-audit --no-fund)
	@echo "==> buf"
	command -v buf >/dev/null 2>&1 || go install github.com/bufbuild/buf/cmd/buf@v1.47.2
	@echo "Bootstrap complete. Run 'make infra-up' next."

.PHONY: infra-up
infra-up: ## Start the local dependency plane (Postgres, Redis, emulators, GCS)
	docker compose -f deploy/docker-compose.yml up -d
	@echo "Waiting for Postgres and Redis..."
	@until docker compose -f deploy/docker-compose.yml exec -T postgres pg_isready -U video_platform >/dev/null 2>&1; do sleep 1; done
	@echo "Dependency plane ready."
	@echo "  Postgres  localhost:5432   (video_platform/video_platform)"
	@echo "  Redis     localhost:6379"
	@echo "  Bigtable  localhost:8086   (emulator)"
	@echo "  Pub/Sub   localhost:8087   (emulator)"
	@echo "  GCS       localhost:4443   (fake-gcs-server)"
	@echo "  Jaeger    http://localhost:16686"

.PHONY: infra-down
infra-down: ## Stop the dependency plane
	docker compose -f deploy/docker-compose.yml down

.PHONY: infra-reset
infra-reset: ## Stop the dependency plane and delete its data
	docker compose -f deploy/docker-compose.yml down -v

##@ Contracts

.PHONY: proto
proto: ## Regenerate gRPC stubs for every language
	(cd proto && buf generate)
	@echo "Stubs regenerated. They are gitignored and rebuilt on demand, so a"
	@echo "stale checked-in stub can never disagree with the contract."

.PHONY: proto-lint
proto-lint: ## Lint the protobuf definitions
	(cd proto && buf lint)

.PHONY: proto-breaking
proto-breaking: ## Fail if the contracts break compatibility with main
	(cd proto && buf breaking --against '.git#branch=main')

##@ Development

.PHONY: dev
dev: ## Run every service locally (requires infra-up)
	@command -v overmind >/dev/null 2>&1 || { echo "Install overmind or run services individually: https://github.com/DarthSim/overmind"; exit 1; }
	overmind start -f deploy/Procfile

.PHONY: dev-go
dev-go: ## Run only the Go services
	(cd services && for svc in $(GO_SERVICES); do (cd $$svc && go run ./cmd/server &); done; wait)

##@ Quality

.PHONY: test
test: test-go test-node test-web test-python test-jvm ## Run every test suite

.PHONY: smoke
smoke: ## Drive the real HTTP paths end to end (requires infra-up)
	# Unit tests cannot catch a service that never registered a route — the
	# gateway would just 503 in production and every test would still be green.
	bash tools/smoke/smoke.sh

.PHONY: test-go
test-go: ## Run the Go test suites
	(cd services && go test $(GO_MODULES))

.PHONY: test-node
test-node: ## Run the Node test suites (needs Redis from infra-up)
	for svc in $(NODE_SERVICES); do (cd services/$$svc && npm test); done

.PHONY: test-web
test-web: ## Run the web test suite
	(cd web && npx vitest run)

.PHONY: test-python
test-python: ## Run the Python test suites in a container
	# Installs each package's own dependencies rather than a hand-listed set.
	# A list here goes stale the moment a service adds an import, and the
	# failure looks like a broken test rather than a missing dependency. This
	# is also exactly what CI does, so the two cannot drift.
	# A named volume for pip's cache. Without it every run re-downloads every
	# wheel — apache-beam alone is most of a minute on a good connection — and
	# a slow network turns a passing suite into a read timeout that reads like
	# a broken build.
	for dir in $(PY_PACKAGES); do \
		echo "==> $$dir"; \
		docker run --rm \
			-v "$(PWD)/$$dir:/app" -v video-platform-pip-cache:/root/.cache/pip -w /app \
			python:3.12-slim \
			sh -c "pip install -q --retries 5 --timeout 60 -e '.[dev]' && python -m pytest tests -q"; \
	done

.PHONY: test-jvm
test-jvm: ## Run the JVM test suites (needs a JDK 21 toolchain)
	(cd services/jvm && ./gradlew test)

.PHONY: lint
lint: ## Run every linter
	# `|| true` on the grep is load-bearing: grep exits 1 when it selects
	# nothing, and with pipefail that would fail the whole target on a clean
	# tree. Capture the output and test it instead.
	unformatted=$$(cd services && gofmt -l $(GO_SERVICES) pkg 2>/dev/null | grep -v '/gen/' || true)
	if [ -n "$$unformatted" ]; then
		echo "gofmt violations:"
		echo "$$unformatted"
		echo "Run 'make fmt' to fix."
		exit 1
	fi
	(cd services && go vet $(GO_MODULES))
	(cd proto && buf lint)
	for svc in $(NODE_SERVICES); do
		if [ -d services/$$svc/node_modules ]; then
			(cd services/$$svc && npx tsc --noEmit)
		else
			echo "skipping $$svc typecheck: run 'make bootstrap' first"
		fi
	done
	if [ -d web/node_modules ]; then (cd web && npx tsc --noEmit); else echo "skipping web typecheck: run 'make bootstrap' first"; fi
	(cd infra/terraform && terraform fmt -recursive -check)

.PHONY: fmt
fmt: ## Format everything
	(cd services && gofmt -w $(GO_SERVICES) pkg)
	(cd infra/terraform && terraform fmt -recursive)

##@ Build

.PHONY: build
# Depends on proto: the stubs are generated rather than committed, and Docker
# builds from the filesystem, so an image built without them fails on a
# package that exists nowhere in the checkout.
build: proto ## Build every container image
	for svc in $(GO_SERVICES); do \
		if [ -f services/$$svc/Dockerfile ]; then \
			docker build -f services/$$svc/Dockerfile --build-arg SERVICE=$$svc -t $(REGISTRY)/$$svc:$(IMAGE_TAG) .; \
		else \
			docker build -f services/Dockerfile.go --build-arg SERVICE=$$svc -t $(REGISTRY)/$$svc:$(IMAGE_TAG) .; \
		fi; \
	done
	for svc in $(NODE_SERVICES); do \
		docker build -f services/api-gateway/Dockerfile --build-arg SERVICE=$$svc -t $(REGISTRY)/$$svc:$(IMAGE_TAG) .; \
	done
	for svc in $(PY_SERVICES); do \
		docker build -f services/Dockerfile.python --build-arg SERVICE=$$svc -t $(REGISTRY)/$$svc:$(IMAGE_TAG) .; \
	done
	for svc in $(JVM_SERVICES); do \
		docker build -f services/jvm/Dockerfile --build-arg SERVICE=$$svc -t $(REGISTRY)/$$svc:$(IMAGE_TAG) .; \
	done
	docker build -f web/Dockerfile -t $(REGISTRY)/web:$(IMAGE_TAG) .

.PHONY: push
push: ## Push every image to Artifact Registry
	for svc in $(GO_SERVICES) $(NODE_SERVICES) $(PY_SERVICES) $(JVM_SERVICES) web; do \
		docker push $(REGISTRY)/$$svc:$(IMAGE_TAG); \
	done

##@ Infrastructure

.PHONY: tf-init
tf-init: ## Initialise Terraform
	(cd infra/terraform && terraform init)

.PHONY: tf-plan
tf-plan: ## Plan infrastructure changes
	(cd infra/terraform && terraform plan -var="project_id=$(PROJECT_ID)" -var="environment=dev")

.PHONY: tf-apply
tf-apply: ## Apply infrastructure changes
	(cd infra/terraform && terraform apply -var="project_id=$(PROJECT_ID)" -var="environment=dev")

.PHONY: tf-validate
tf-validate: ## Validate the Terraform configuration
	(cd infra/terraform && terraform init -backend=false >/dev/null && terraform validate)

.PHONY: pipeline-launch
pipeline-launch: ## Launch the watch-events Dataflow job (PROJECT_ID=, UPDATE=true to update)
	PROJECT_ID=$(PROJECT_ID) ENVIRONMENT=$(or $(ENVIRONMENT),prod) UPDATE=$(or $(UPDATE),false) \
		pipelines/watch-events/launch.sh

.PHONY: pipeline-test
pipeline-test: ## Run the watch-events pipeline tests
	(cd pipelines/watch-events && python -m pytest tests -q)

.PHONY: secrets-keygen
secrets-keygen: ## Generate and upload the externally-supplied secrets (PROJECT_ID=, ENVIRONMENT=)
	PROJECT_ID=$(PROJECT_ID) ENVIRONMENT=$(or $(ENVIRONMENT),prod) tools/secrets/generate-keys.sh

.PHONY: secrets-sync
secrets-sync: ## Sync Secret Manager values into Kubernetes Secrets (PROJECT_ID=, ENVIRONMENT=)
	PROJECT_ID=$(PROJECT_ID) ENVIRONMENT=$(or $(ENVIRONMENT),prod) tools/secrets/sync.sh

.PHONY: secrets-check
secrets-check: ## Report which secrets are missing a value, without changing anything
	PROJECT_ID=$(PROJECT_ID) ENVIRONMENT=$(or $(ENVIRONMENT),prod) DRY_RUN=true tools/secrets/sync.sh

.PHONY: k8s-render
k8s-render: ## Render the Kubernetes manifests for an environment (ENV=prod)
	kubectl kustomize infra/k8s/overlays/$(or $(ENV),prod)

.PHONY: k8s-apply
k8s-apply: ## Apply the Kubernetes manifests (ENV=prod)
	kubectl apply -k infra/k8s/overlays/$(or $(ENV),prod)

.PHONY: migrate
migrate: ## Apply database migrations locally
	# Each service owns its own database, so these are applied per-database
	# rather than all into one. The JVM services are absent on purpose: Flyway
	# runs their migrations at startup and records what it applied, so doing it
	# here as well would fight it.
	#
	# The search index is not listed either — it is an ALTER on `videos`, so it
	# belongs to video-service and ships as its Flyway V2.
	for f in services/*/migrations/*.sql; do \
		[ -e "$$f" ] || continue; \
		svc=$$(echo $$f | cut -d/ -f2 | sed 's/-service//'); \
		echo "==> $$f -> video_platform_$$svc"; \
		docker compose -f deploy/docker-compose.yml exec -T postgres \
			psql -U video_platform -d video_platform_$$svc -v ON_ERROR_STOP=1 < $$f; \
	done

##@ Operations

.PHONY: logs
logs: ## Tail the dependency plane logs
	docker compose -f deploy/docker-compose.yml logs -f

.PHONY: clean
clean: ## Remove build output and generated code
	rm -rf services/pkg/gen services/*/gen web/.next
	find . -name '*.pb.go' -delete
	(cd services && go clean -cache -testcache)
