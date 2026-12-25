# ongrid Makefile — 唯一构建/测试/部署入口（gospec 红线）
# 所有 CI / Dockerfile / README 都应只调 make target，禁裸 go build / docker build。

MODULE      := github.com/ongridio/ongrid
BIN_DIR     := bin
VERSION     := $(shell cat VERSION 2>/dev/null || git describe --tags --always --dirty 2>/dev/null || echo v0.0.0-dev)
LDFLAGS     := -X main.version=$(VERSION)
GO_BUILD    := go build -trimpath -ldflags '$(LDFLAGS)'

# Release/packaging paths
ifneq ($(filter command line environment,$(origin PLATFORM)),)
PLATFORM_PARTS := $(subst /, ,$(PLATFORM))
TARGET_OS   ?= $(word 1,$(PLATFORM_PARTS))
TARGET_ARCH ?= $(word 2,$(PLATFORM_PARTS))
else
TARGET_OS   ?= linux
TARGET_ARCH ?= amd64
PLATFORM    ?= $(TARGET_OS)/$(TARGET_ARCH)
endif
PACKAGE_TARGET := $(TARGET_OS)-$(TARGET_ARCH)
# Package payloads stay architecture-specific for compatibility with existing
# download URLs and upgrade clients. Edge binaries remain external CNB assets,
# and every production package caches both architectures so mixed fleets can
# be upgraded; device dispatch still selects the matching architecture.
PACKAGE_EDGE_TARGETS ?= linux-amd64 linux-arm64
EDGE_PLUGIN_ARCHES ?= linux-amd64
STAGE       := dist/stage/ongrid-$(VERSION)-$(PACKAGE_TARGET)
OUT         := dist/out
PACKAGE_CLEAN ?= 1
# Local builds default to amd64. Release publishing produces one multi-arch
# manifest independently of the manager package architecture.
CLOUD_IMAGE_PLATFORMS ?= linux/amd64,linux/arm64
CLOUD_IMAGE_REPO ?= docker.cnb.cool/ongridio/ongrid
CLOUD_MANAGER_IMAGE_REF ?= $(CLOUD_IMAGE_REPO):$(VERSION)
CLOUD_CMDB_IMAGE_REF ?= $(CLOUD_IMAGE_REPO)/ongrid-cmdb:$(VERSION)
CLOUD_WEB_IMAGE_REF ?= $(CLOUD_IMAGE_REPO)/ongrid-web:$(VERSION)
FRONTIER_VERSION ?= 1.2.6
FRONTIER_SOURCE_IMAGES ?= docker.io/singchia/frontier:$(FRONTIER_VERSION)
FRONTIER_MIRROR_IMAGE ?= $(CLOUD_IMAGE_REPO)/frontier:$(FRONTIER_VERSION)
K8S_EDGE_IMAGE_PLATFORM ?= linux/amd64
K8S_EDGE_IMAGE_PLATFORMS ?= linux/amd64,linux/arm64
K8S_EDGE_IMAGE_TAG ?= $(VERSION)
K8S_EDGE_IMAGE_REPO ?= docker.cnb.cool/ongridio/ongrid-edge
K8S_EDGE_IMAGE_REF ?= $(K8S_EDGE_IMAGE_REPO):$(K8S_EDGE_IMAGE_TAG)
# Edge installer payloads are direct CNB Release attachments. Public
# dependencies use an immutable tag derived from every upstream version and
# are uploaded only once; the small self-developed binary follows VERSION.
EDGE_ATTACHMENT_TARGETS ?= linux-amd64 linux-arm64
OBI_VERSION ?= 0.14.0-ongrid.5
EDGE_DEPS_TAG ?= edge-deps-layout2-obi$(OBI_VERSION)-o$(OTELCOL_VERSION)-n$(NODE_EXPORTER_VERSION)-pr$(PROCESS_EXPORTER_VERSION)-my$(MYSQLD_EXPORTER_VERSION)-pg$(POSTGRES_EXPORTER_VERSION)-r$(REDIS_EXPORTER_VERSION)-m$(MONGODB_EXPORTER_VERSION)
EDGE_ATTACHMENTS_OUT ?= $(OUT)/edge-attachments
CNB_RELEASE_BASE_URL ?= https://cnb.cool/ongridio/ongrid-edge/-/releases/download
CNB_REPO_SLUG ?= ongridio/ongrid-edge
CNB_ATTACHMENTS_IMAGE ?= cnbcool/attachments@sha256:37c2d53fed9accee6ea0a509a05a4d05e4b36af37d5319451c2284e287b9e935
CNB_API_ENDPOINT ?= https://api.cnb.cool
CNB_RELEASE_TARGET_COMMITISH ?= main
K8S_CHART_VERSION ?= $(patsubst v%,%,$(VERSION))
K8S_CHART_PACKAGE ?= $(BIN_DIR)/k8s/ongrid-edge.tgz
K8S_CHART_REF ?= oci://helm.cnb.cool/ongridio/ongrid-edge
K8S_CHART_PUSH_TARGET ?= oci://helm.cnb.cool/ongridio
CNB_HELM_REGISTRY ?= helm.cnb.cool
CNB_HELM_USERNAME ?= cnb
RELEASE_MANIFEST_PLATFORM_FILTER ?= $(CURDIR)/scripts/release-manifest-platforms.jq
RELEASE_IMAGE_PUBLISHER ?= $(CURDIR)/scripts/publish-release-image.sh
RELEASE_IMAGE_PLATFORM_PUBLISHER ?= $(CURDIR)/scripts/publish-release-image-platform.sh
RELEASE_IMAGE_MANIFEST_MERGER ?= $(CURDIR)/scripts/merge-release-image-manifest.sh
RELEASE_IMAGE_PLATFORM ?= linux/amd64
RELEASE_IMAGE_DIGEST_DIR ?= dist/release-digests
RELEASE_IMAGE_METADATA_FILE ?= $(RELEASE_IMAGE_DIGEST_DIR)/manager-$(subst /,-,$(RELEASE_IMAGE_PLATFORM)).metadata.json
RELEASE_IMAGE_DIGEST_FILE ?= $(RELEASE_IMAGE_DIGEST_DIR)/manager-$(subst /,-,$(RELEASE_IMAGE_PLATFORM)).digest
RELEASE_MANAGER_AMD64_DIGEST_FILE ?= $(RELEASE_IMAGE_DIGEST_DIR)/manager-linux-amd64.digest
RELEASE_MANAGER_ARM64_DIGEST_FILE ?= $(RELEASE_IMAGE_DIGEST_DIR)/manager-linux-arm64.digest

.DEFAULT_GOAL := help

# ----------------------------------------------------------------------------
# help
# ----------------------------------------------------------------------------

.PHONY: help
help: ## 列出全部 target
	@awk 'BEGIN{FS=":.*##"; printf "Usage: make \033[36m<target>\033[0m\n\nTargets:\n"} \
	     /^[a-zA-Z0-9_\/-]+:.*##/ {printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ----------------------------------------------------------------------------
# build
# ----------------------------------------------------------------------------

.PHONY: build build-ongrid build-ongrid-cmdb build-ongrid-edge
build: build-ongrid build-ongrid-cmdb build-ongrid-edge ## 构建 ongrid、CMDB 与 ongrid-edge

build-ongrid: ## 构建云端 ongrid
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD) -o $(BIN_DIR)/ongrid ./cmd/ongrid

build-ongrid-cmdb: ## 构建 CMDB 独立服务
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD) -o $(BIN_DIR)/ongrid-cmdb ./cmd/ongrid-cmdb

build-ongrid-edge: ## 构建边端 ongrid-edge
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD) -o $(BIN_DIR)/ongrid-edge ./cmd/ongrid-edge

# ----------------------------------------------------------------------------
# test
# ----------------------------------------------------------------------------

.PHONY: test test-race test-integration test-e2e test-e2e-live
.PHONY: test-apm-acceptance
test-apm-acceptance: ## APM 查询、日志关联、告警、容量和按需 Profiling 验收（独立 Docker）
	APM_TEST_LOAD=1 scripts/apm-test/run.sh
	scripts/apm-test/run-logs.sh
	scripts/apm-test/run-profiles.sh
	npm run typecheck --prefix web
	npm test --prefix web -- --run src/api/apm.test.ts src/pages/Apm.test.tsx src/pages/Logs.test.tsx src/pages/DailyTools.test.tsx src/pages/Traces.test.tsx --maxWorkers=2 --minWorkers=2 --testTimeout=20000

test: ## 单元测试
	go test ./...

test-race: ## 单元测试 + race
	go test -race ./...

.PHONY: test-k8s-capabilities
test-k8s-capabilities: ## 隔离 Linux 环境验证节点 JVM attach 权限（需要 root/sudo）
	@test "$$(uname -s)" = Linux || { echo 'Linux is required'; exit 1; }
	@set -eu; tmp_dir=$$(mktemp -d); trap 'rm -rf "$$tmp_dir"' EXIT; \
	go test -race -c -o "$$tmp_dir/edge.test" ./internal/edgeagent/k8s/hostruntime; \
	if [ "$$(id -u)" = 0 ]; then \
		env ONGRID_TEST_K8S_CAPABILITIES=1 "$$tmp_dir/edge.test" -test.v -test.timeout=45s -test.run='^TestK8sHostCapabilitiesSurviveJVMAttach$$'; \
	else \
		sudo env ONGRID_TEST_K8S_CAPABILITIES=1 "$$tmp_dir/edge.test" -test.v -test.timeout=45s -test.run='^TestK8sHostCapabilitiesSurviveJVMAttach$$'; \
	fi

.PHONY: test-k8s-autoapm
test-k8s-autoapm: ## 隔离 Linux 环境验证 Chart 权限与非 root OBI 采集（需要 root 和固定版插件）
	@test "$$(uname -s)" = Linux && test "$$(id -u)" = 0 || { echo 'Run as root in isolated Linux with the Chart capabilities'; exit 1; }
	@test -x "$${ONGRID_TEST_AUTOAPM_BIN_DIR}/obi" && test -x "$${ONGRID_TEST_AUTOAPM_BIN_DIR}/otelcol-contrib"
	@set -eu; tmp_dir=$$(mktemp -d); trap 'rm -rf "$$tmp_dir"' EXIT; \
	go test -race -c -o "$$tmp_dir/edge.test" ./internal/edgeagent/k8s/hostruntime; \
	go test -race -c -o "$$tmp_dir/autoapm.test" ./internal/edgeagent/plugins/autoapm; \
	env ONGRID_TEST_K8S_AUTOAPM_BINARY="$$tmp_dir/autoapm.test" "$$tmp_dir/edge.test" -test.v -test.timeout=7m -test.run='^TestK8sHostAutoAPMIntegration$$'

.PHONY: test-edge-metrics-env
test-edge-metrics-env: ## Edge 诊断端口安装配置保留检查
	bash -n deploy/install/edge/install.sh deploy/install/edge/install-edge.sh
	python3 scripts/test-edge-metrics-env.py

.PHONY: test-edge-root-install
test-edge-root-install: ## Edge root 安装、重装和升级回归检查（隔离容器）
	docker run --rm --network none --mount "type=bind,source=$(CURDIR),target=/src,readonly" \
		ubuntu:22.04 bash /src/scripts/test-edge-root-install.sh

test-integration: ## 集成测试（build tag: integration）
	go test -tags=integration ./...

test-e2e: ## E2E（默认 fakes，无外部凭证；catalog: docs/test/e2e-catalog.md）
	go test -tags=e2e -count=1 ./tests/e2e/...

test-e2e-live: ## E2E live mode（用 tests/e2e/secrets.local.env 打通真实外部服务）
	E2E_LIVE_ALL=1 go test -tags=e2e -count=1 -timeout=15m ./tests/e2e/...

# ----------------------------------------------------------------------------
# lint
# ----------------------------------------------------------------------------

.PHONY: lint arch-lint
lint: ## 运行 golangci-lint
	golangci-lint run

ARCH_LINT ?= go-arch-lint
.PHONY: tools-arch test-arch-policy
tools-arch: ## 安装固定版本的架构检查工具
	go install github.com/fe3dback/go-arch-lint@v1.19.0

arch-lint: ## 校验生产代码 BC 边界（缺少工具时明确失败）
	@command -v $(ARCH_LINT) >/dev/null 2>&1 || { echo "go-arch-lint not installed; run make tools-arch" >&2; exit 1; }
	$(ARCH_LINT) check

test-arch-policy: ## 验证架构规则确实拒绝跨域和跨层 import
	python3 scripts/test-arch-policy.py --binary $(ARCH_LINT)

# ----------------------------------------------------------------------------
# proto
# ----------------------------------------------------------------------------

.PHONY: proto lint-proto
lint-proto: ## [api] 校验 Kubernetes、设置和 Agent 观测 API
	cd api && buf lint \
		--config '{"version":"v2","lint":{"use":["STANDARD"],"except":["PACKAGE_DIRECTORY_MATCH"]}}' \
		--path manager/k8s/v1/k8s.proto --path manager/setting/v1/setting.proto \
		--path manager/agenttrace/v1/agenttrace.proto

proto: ## [api] 重新生成 proto（优先 buf，回退 protoc + protoc-gen-go/grpc）
	@if command -v buf >/dev/null 2>&1; then \
		echo "buf generate"; \
		cd api && buf generate; \
	else \
		echo "buf not installed; falling back to protoc"; \
		command -v protoc >/dev/null 2>&1 || { echo "protoc also missing"; exit 1; }; \
		command -v protoc-gen-go >/dev/null 2>&1 || { echo "protoc-gen-go missing (go install google.golang.org/protobuf/cmd/protoc-gen-go@latest)"; exit 1; }; \
		command -v protoc-gen-go-grpc >/dev/null 2>&1 || { echo "protoc-gen-go-grpc missing (go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest)"; exit 1; }; \
		mkdir -p api/gen; \
		cd api && protoc --proto_path=. \
			--go_out=gen --go_opt=paths=source_relative \
			--go-grpc_out=gen --go-grpc_opt=paths=source_relative \
			--go-grpc_opt=require_unimplemented_servers=true \
			$$(find . -name '*.proto' -not -path './gen/*' -print); \
	fi

# ----------------------------------------------------------------------------
# docker
# ----------------------------------------------------------------------------

ONGRID_DOCKERFILE ?= deploy/Dockerfile.ongrid
ONGRID_BUILD_CONTEXT ?= .
# Override on build hosts without gcr.io access:
#   make docker-ongrid-cmdb ONGRID_CMDB_RUNTIME_IMAGE=gcr.m.daocloud.io/distroless/base-debian12:nonroot
ONGRID_CMDB_RUNTIME_IMAGE ?= gcr.io/distroless/base-debian12:nonroot

.PHONY: docker docker-ongrid docker-ongrid-cmdb docker-ongrid-edge
docker: docker-ongrid docker-ongrid-cmdb docker-ongrid-edge ## 构建全部镜像

docker-ongrid: ## 构建 ongrid 镜像
	docker build --build-arg VERSION=$(VERSION) -t ongrid:$(VERSION) -f "$(ONGRID_DOCKERFILE)" "$(ONGRID_BUILD_CONTEXT)"

docker-ongrid-cmdb: ## 构建 CMDB 独立服务镜像
	docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg RUNTIME_IMAGE=$(ONGRID_CMDB_RUNTIME_IMAGE) \
		-t ongrid-cmdb:$(VERSION) \
		-f deploy/Dockerfile.ongrid-cmdb "$(ONGRID_BUILD_CONTEXT)"

docker-ongrid-edge: ## 构建 ongrid-edge 镜像
	docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg NODE_EXPORTER_VERSION=$(NODE_EXPORTER_VERSION) \
		--build-arg PROCESS_EXPORTER_VERSION=$(PROCESS_EXPORTER_VERSION) \
		--build-arg OBI_VERSION=$(OBI_VERSION) \
		--build-arg EDGE_DEPS_TAG=$(EDGE_DEPS_TAG) \
		--build-arg OTELCOL_VERSION=$(OTELCOL_VERSION) \
		-t ongrid-edge:$(VERSION) \
		-f deploy/Dockerfile.ongrid-edge .

# ----------------------------------------------------------------------------
# compose
# ----------------------------------------------------------------------------

COMPOSE ?= docker compose
COMPOSE_ARGS ?= -f deploy/docker-compose.yml
COMPOSE_SERVICES ?=

.PHONY: compose-up compose-down
compose-up: ## 本地 docker compose 启动
	$(COMPOSE) $(COMPOSE_ARGS) up -d $(COMPOSE_SERVICES)

compose-down: ## 本地 docker compose 停止
	$(COMPOSE) $(COMPOSE_ARGS) down

# ----------------------------------------------------------------------------
# run
# ----------------------------------------------------------------------------

.PHONY: run-ongrid run-ongrid-cmdb run-ongrid-edge
run-ongrid: ## 本地直接跑 ongrid
	go run ./cmd/ongrid

run-ongrid-cmdb: ## 本地直接跑 CMDB 独立服务
	ONGRID_HTTP_ADDR=$${ONGRID_CMDB_HTTP_ADDR:-:8082} \
	ONGRID_METRICS_ADDR=$${ONGRID_CMDB_METRICS_ADDR:-:9102} \
	go run ./cmd/ongrid-cmdb

run-ongrid-edge: ## 本地直接跑 ongrid-edge
	go run ./cmd/ongrid-edge

# ----------------------------------------------------------------------------
# Release / packaging
# ----------------------------------------------------------------------------
# Produces a release tarball ready to scp to any Linux box with docker +
# docker compose installed. Compose runtime images are pulled from CNB:
#
#     dist/out/ongrid-$(VERSION)-linux-amd64.tar.xz
#     dist/out/ongrid-$(VERSION)-linux-arm64.tar.xz
#
# Pipeline:
#   1. build-edge-attachments — build public dependency archives plus the
#      release-versioned ongrid-edge binaries for direct CNB downloads.
#   2. package — stage the thin Compose installer without those binaries.

.PHONY: build-linux
build-linux: ## [release] 交叉编译 ongrid linux/amd64
	@mkdir -p $(BIN_DIR)/linux-amd64
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
		go build -trimpath -ldflags "-s -w $(LDFLAGS)" \
		-o $(BIN_DIR)/linux-amd64/ongrid ./cmd/ongrid
	@echo "built $(BIN_DIR)/linux-amd64/ongrid"

.PHONY: build-edge-all
build-edge-all: build-edge-linux-amd64 build-edge-linux-arm64 build-edge-darwin-amd64 build-edge-darwin-arm64 ## [release] 交叉编译 ongrid-edge 全部 4 个目标
	@echo "built all edge binaries in $(BIN_DIR)/<os>-<arch>/ongrid-edge"

.PHONY: build-edge-linux-amd64
build-edge-linux-amd64: ## [release] edge linux/amd64
	@mkdir -p $(BIN_DIR)/linux-amd64
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
		go build -trimpath -ldflags "-s -w $(LDFLAGS)" \
		-o $(BIN_DIR)/linux-amd64/ongrid-edge ./cmd/ongrid-edge

.PHONY: build-edge-linux-arm64
build-edge-linux-arm64: ## [release] edge linux/arm64
	@mkdir -p $(BIN_DIR)/linux-arm64
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
		go build -trimpath -ldflags "-s -w $(LDFLAGS)" \
		-o $(BIN_DIR)/linux-arm64/ongrid-edge ./cmd/ongrid-edge

.PHONY: build-edge-darwin-amd64
build-edge-darwin-amd64: ## [release] edge darwin/amd64
	@mkdir -p $(BIN_DIR)/darwin-amd64
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 \
		go build -trimpath -ldflags "-s -w $(LDFLAGS)" \
		-o $(BIN_DIR)/darwin-amd64/ongrid-edge ./cmd/ongrid-edge

.PHONY: build-edge-darwin-arm64
build-edge-darwin-arm64: ## [release] edge darwin/arm64
	@mkdir -p $(BIN_DIR)/darwin-arm64
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 \
		go build -trimpath -ldflags "-s -w $(LDFLAGS)" \
		-o $(BIN_DIR)/darwin-arm64/ongrid-edge ./cmd/ongrid-edge

.PHONY: docker-build
docker-build: ## [release] 构建 ongrid:$(VERSION) 镜像（默认 linux/amd64，可用 PLATFORM 覆盖）
	docker buildx build \
		--platform $(PLATFORM) \
		--build-arg VERSION=$(VERSION) \
		-t ongrid:$(VERSION) \
		-f deploy/Dockerfile.ongrid \
		$(DOCKER_BUILD_CACHE_ARGS) \
		--load .

# Frontend SPA + nginx (ADR-008). The image bakes web/dist/ into nginx so it
# can serve standalone; nginx.conf and TLS certs are bind-mounted at runtime.
.PHONY: build-web
build-web: ## [release] 编译前端 SPA 到 web/dist/
	cd web && npm ci && npm run build

.PHONY: docker-build-web
WEB_DOCKERFILE ?= deploy/Dockerfile.web
WEB_BUILD_CONTEXT ?= .
docker-build-web: ## [release] 构建 ongrid-web:$(VERSION) 镜像（前端 SPA + nginx）
	docker buildx build \
		--platform $(PLATFORM) \
		--build-arg VERSION=$(VERSION) \
		-t ongrid-web:$(VERSION) \
		-f "$(WEB_DOCKERFILE)" \
		$(DOCKER_BUILD_WEB_CACHE_ARGS) \
		--load "$(WEB_BUILD_CONTEXT)"

.PHONY: docker-push-cloud-manager docker-push-cloud-manager-platform docker-merge-cloud-manager docker-push-cloud-cmdb docker-push-cloud-web docker-push-cloud-images docker-push-release-images release-image-refs verify-release-images test-release-manifest-filter test-release-image-publish
docker-push-cloud-manager: ## [release] 发布 manager 多架构镜像到 CNB（兼容本地串行发布）
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(CLOUD_MANAGER_IMAGE_REF)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- docker buildx build \
		--platform $(CLOUD_IMAGE_PLATFORMS) \
		--build-arg VERSION=$(VERSION) \
		-t $(CLOUD_MANAGER_IMAGE_REF) \
		-f deploy/Dockerfile.ongrid \
		$(DOCKER_BUILD_CACHE_ARGS) \
		--push .

docker-push-cloud-manager-platform: ## [release] 发布一个原生 manager 平台 digest，供 CI 并行聚合
	bash "$(RELEASE_IMAGE_PLATFORM_PUBLISHER)" \
		"$(CLOUD_MANAGER_IMAGE_REF)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		"$(RELEASE_IMAGE_METADATA_FILE)" \
		"$(RELEASE_IMAGE_DIGEST_FILE)" \
		-- docker buildx build \
		--platform "$(RELEASE_IMAGE_PLATFORM)" \
		--build-arg VERSION=$(VERSION) \
		--provenance=false \
		--metadata-file "$(RELEASE_IMAGE_METADATA_FILE)" \
		--output "type=image,name=$(CLOUD_IMAGE_REPO),push-by-digest=true,name-canonical=true,push=true" \
		-f deploy/Dockerfile.ongrid \
		$(DOCKER_BUILD_CACHE_ARGS) \
		.

docker-merge-cloud-manager: ## [release] 将原生 amd64/arm64 manager digest 聚合为不可变版本标签
	bash "$(RELEASE_IMAGE_MANIFEST_MERGER)" \
		"$(CLOUD_MANAGER_IMAGE_REF)" \
		"$(CLOUD_IMAGE_REPO)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		"$(RELEASE_MANAGER_AMD64_DIGEST_FILE)" \
		"$(RELEASE_MANAGER_ARM64_DIGEST_FILE)"

docker-push-cloud-cmdb: ## [release] 发布 CMDB 多架构镜像到 CNB
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(CLOUD_CMDB_IMAGE_REF)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- docker buildx build \
		--platform $(CLOUD_IMAGE_PLATFORMS) \
		--build-arg VERSION=$(VERSION) \
		-t $(CLOUD_CMDB_IMAGE_REF) \
		-f deploy/Dockerfile.ongrid-cmdb \
		$(DOCKER_BUILD_CACHE_ARGS) \
		--push .

docker-push-cloud-web: ## [release] 发布 Web 多架构镜像到 CNB
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(CLOUD_WEB_IMAGE_REF)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- docker buildx build \
		--platform $(CLOUD_IMAGE_PLATFORMS) \
		--build-arg VERSION=$(VERSION) \
		-t $(CLOUD_WEB_IMAGE_REF) \
		-f deploy/Dockerfile.web \
		$(DOCKER_BUILD_WEB_CACHE_ARGS) \
		--push .

docker-push-cloud-images: docker-push-cloud-manager docker-push-cloud-cmdb docker-push-cloud-web ## [release] 发布 manager + CMDB + Web 多架构镜像到 CNB

.PHONY: docker-build-k8s-edge docker-push-k8s-edge k8s-edge-image-ref
docker-build-k8s-edge: ## [dev] 构建本地 Kubernetes ongrid-edge 镜像（默认 linux/amd64）
	docker buildx build \
		--platform $(K8S_EDGE_IMAGE_PLATFORM) \
		--build-arg VERSION=$(VERSION) \
		--build-arg NODE_EXPORTER_VERSION=$(NODE_EXPORTER_VERSION) \
		--build-arg PROCESS_EXPORTER_VERSION=$(PROCESS_EXPORTER_VERSION) \
		--build-arg OBI_VERSION=$(OBI_VERSION) \
		--build-arg EDGE_DEPS_TAG=$(EDGE_DEPS_TAG) \
		--build-arg OTELCOL_VERSION=$(OTELCOL_VERSION) \
		-t ongrid-edge:$(VERSION) \
		-t $(K8S_EDGE_IMAGE_REF) \
		-f deploy/Dockerfile.ongrid-edge \
		--load .

docker-push-k8s-edge: ## [release] 发布 Kubernetes ongrid-edge 多架构镜像到 CNB
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(K8S_EDGE_IMAGE_REF)" \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- docker buildx build \
		--platform $(K8S_EDGE_IMAGE_PLATFORMS) \
		--build-arg VERSION=$(VERSION) \
		--build-arg NODE_EXPORTER_VERSION=$(NODE_EXPORTER_VERSION) \
		--build-arg PROCESS_EXPORTER_VERSION=$(PROCESS_EXPORTER_VERSION) \
		--build-arg OBI_VERSION=$(OBI_VERSION) \
		--build-arg EDGE_DEPS_TAG=$(EDGE_DEPS_TAG) \
		--build-arg OTELCOL_VERSION=$(OTELCOL_VERSION) \
		-t $(K8S_EDGE_IMAGE_REF) \
		-f deploy/Dockerfile.ongrid-edge \
		--push .

k8s-edge-image-ref:
	@printf '%s\n' "$(K8S_EDGE_IMAGE_REF)"

docker-push-release-images: docker-push-cloud-images docker-push-k8s-edge ## [release] 发布全部项目自身多架构镜像

release-image-refs: ## [release] 打印本次发布的项目自身镜像
	@printf '%s\n' "$(CLOUD_MANAGER_IMAGE_REF)" "$(CLOUD_CMDB_IMAGE_REF)" "$(CLOUD_WEB_IMAGE_REF)" "$(K8S_EDGE_IMAGE_REF)"

verify-release-images: ## [release] 校验项目自身镜像均包含 amd64 + arm64 manifest
	@command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }
	bash scripts/verify-release-images.sh \
		"$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		"$(CLOUD_MANAGER_IMAGE_REF)" \
		"$(CLOUD_CMDB_IMAGE_REF)" \
		"$(CLOUD_WEB_IMAGE_REF)" \
		"$(K8S_EDGE_IMAGE_REF)"

test-release-manifest-filter: ## [test] 校验 release manifest 架构过滤器
	@command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }
	@printf '%s\n' '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}},{"platform":{"os":"linux","architecture":"arm64"}},{"platform":{"os":"unknown","architecture":"unknown"}}]}' \
		| jq -e -f "$(RELEASE_MANIFEST_PLATFORM_FILTER)" >/dev/null
	@! printf '%s\n' '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}}]}' \
		| jq -e -f "$(RELEASE_MANIFEST_PLATFORM_FILTER)" >/dev/null

test-release-image-publish: test-release-manifest-filter ## [test] 校验 release 镜像幂等发布
	bash scripts/test-publish-release-image.sh
	bash scripts/test-release-image-platform-publish.sh

.PHONY: verify-compose-images
verify-compose-images: ## [test] 校验正式安装使用 CNB、开发环境使用固定镜像
	bash scripts/verify-cnb-compose-images.sh

# Optional local-dev fallback for rebuilding the upstream Frontier broker.
# Release packages and Compose deployments use the existing CNB mirror.
FRONTIER_SRC     ?= $(HOME)/frontier
FRONTIER_BUILD_FORCE ?= 1

.PHONY: docker-mirror-broker
docker-mirror-broker: ## [release] 将已发布的 Frontier 镜像同步到 CNB
	@docker buildx imagetools create --dry-run $(FRONTIER_SOURCE_IMAGES) \
		| jq -e -f "$(RELEASE_MANIFEST_PLATFORM_FILTER)" >/dev/null
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(FRONTIER_MIRROR_IMAGE)" "$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- docker buildx imagetools create --tag "$(FRONTIER_MIRROR_IMAGE)" $(FRONTIER_SOURCE_IMAGES)

.PHONY: docker-merge-broker _docker-merge-broker
docker-merge-broker: ## [release] 合并 CNB 中已上传的 Frontier 单平台摘要
	@docker buildx imagetools create --dry-run $(FRONTIER_SOURCE_IMAGES) \
		| jq -e -f "$(RELEASE_MANIFEST_PLATFORM_FILTER)" >/dev/null
	bash "$(RELEASE_IMAGE_PUBLISHER)" \
		"$(FRONTIER_MIRROR_IMAGE)" "$(RELEASE_MANIFEST_PLATFORM_FILTER)" \
		-- $(MAKE) --no-print-directory _docker-merge-broker

_docker-merge-broker:
	docker manifest create --amend "$(FRONTIER_MIRROR_IMAGE)" $(FRONTIER_SOURCE_IMAGES)
	docker manifest push --purge "$(FRONTIER_MIRROR_IMAGE)"

.PHONY: docker-build-broker
docker-build-broker: ## [dev] 从上游源码本地构建 singchia/frontier:$(FRONTIER_VERSION)
	@existing_platform=$$(docker image inspect -f '{{.Os}}/{{.Architecture}}' singchia/frontier:$(FRONTIER_VERSION) 2>/dev/null || true); \
	if [ "$(FRONTIER_BUILD_FORCE)" != "1" ] && [ "$$existing_platform" = "$(PLATFORM)" ]; then \
		echo "[broker] singchia/frontier:$(FRONTIER_VERSION) already present for $(PLATFORM) — skipping rebuild"; \
	else \
		test -d $(FRONTIER_SRC) || { echo "FRONTIER_SRC=$(FRONTIER_SRC) not found and local image is not for $(PLATFORM)"; exit 1; }; \
		docker buildx build \
			--platform $(PLATFORM) \
			-t singchia/frontier:$(FRONTIER_VERSION) \
			-f deploy/Dockerfile.frontier \
			$(DOCKER_BUILD_BROKER_CACHE_ARGS) \
			--load $(FRONTIER_SRC); \
	fi

# Candidate fix, deliberately separate from release and normal broker builds.
FRONTIER_RPC_FIX_IMAGE ?= singchia/frontier:1.2.4-ongrid-rpc.1
.PHONY: docker-build-broker-rpc-fix
docker-build-broker-rpc-fix: ## [dev] 构建待验收的 Frontier v1.2.4 RPC deadline 补丁镜像
	test -d "$(FRONTIER_SRC)"
	docker buildx build --platform $(PLATFORM) \
		--build-context ongrid-frontier-patches=./deploy/frontier-patches \
		-t "$(FRONTIER_RPC_FIX_IMAGE)" -f deploy/Dockerfile.frontier-rpc-fix \
		$(DOCKER_BUILD_BROKER_CACHE_ARGS) --load "$(FRONTIER_SRC)"

FETCH_CURL_FLAGS ?= -fL --retry 3 --retry-all-errors --retry-delay 3 --connect-timeout 15 --speed-time 60 --speed-limit 1024 --show-error

# OpenTelemetry Collector contrib bundle (logs, traces, and profiles plugins).
# Cached under bin/<os>-<arch>/otelcol-contrib. Note: contrib build is
# ~200MB uncompressed per platform — operators wanting a slimmer agent can
# swap in a custom OCB build (otel-collector-builder); we ship contrib so
# default install works without forcing users to compile their own.
OTELCOL_VERSION ?= 0.157.0

.PHONY: fetch-otelcol
fetch-otelcol: ## [release] 下载 otelcol-contrib 到 bin/<os>-<arch>/otelcol-contrib (linux-only)
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/otelcol-contrib; \
		if [ -f $$dest ]; then \
			echo "[otelcol] $$dest already present — skip"; \
			continue; \
		fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		asset=otelcol-contrib_$(OTELCOL_VERSION)_$${os}_$${arch}.tar.gz; \
		base=https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v$(OTELCOL_VERSION); \
		tmpdir=$$(mktemp -d); tgz=$$tmpdir/$$asset; checksums=$$tmpdir/checksums.txt; \
		url=$$base/$$asset; \
		echo "[otelcol] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { rm -rf $$tmpdir; echo "otelcol-contrib download failed for $$target"; exit 1; }; \
		curl $(FETCH_CURL_FLAGS) -o $$checksums $$base/opentelemetry-collector-releases_otelcol-contrib_checksums.txt || { rm -rf $$tmpdir; echo "otelcol-contrib checksums download failed"; exit 1; }; \
		expected=$$(awk -v asset="$$asset" '$$2 == asset || $$2 == "*" asset { print $$1; exit }' $$checksums); \
		test -n "$$expected" || { rm -rf $$tmpdir; echo "otelcol-contrib checksum missing for $$asset"; exit 1; }; \
		if command -v sha256sum >/dev/null 2>&1; then actual=$$(sha256sum $$tgz | awk '{print $$1}'); else actual=$$(shasum -a 256 $$tgz | awk '{print $$1}'); fi; \
		test "$$actual" = "$$expected" || { rm -rf $$tmpdir; echo "otelcol-contrib checksum mismatch for $$asset"; exit 1; }; \
		tar -xzf $$tgz -C $(BIN_DIR)/$$target otelcol-contrib || { rm -rf $$tmpdir; echo "extract failed for $$target"; exit 1; }; \
		chmod +x $$dest; \
		rm -rf $$tmpdir; \
		echo "[otelcol] staged $$dest"; \
	done
	@echo "[otelcol] note: contrib distro is ~200MB per platform; operators wanting smaller agent can build a custom OCB collector and drop it under /usr/local/lib/ongrid-edge/otelcol-contrib"

# node_exporter — host metric source bundled with the edge package
# (CPU / memory / disk / network / load). Without this, install-edge
# leaves the operator without a metric source on the host and Monitor
# panels stay empty. Cached under bin/<os>-<arch>/node_exporter.
NODE_EXPORTER_VERSION ?= 1.8.2

# process-exporter — per-process metrics (groupable by comm / cmdline)
# used to back the "Top N processes timeline" panel via PromQL
# instead of the on-demand gopsutil RPC. Cached under
# bin/<os>-<arch>/process_exporter. Sticks with the Prometheus
# ecosystem (matches node_exporter's deploy + metric-naming model)
# rather than mixing in otelcol hostmetrics.
PROCESS_EXPORTER_VERSION ?= 0.8.4
MYSQLD_EXPORTER_VERSION ?= 0.19.0
POSTGRES_EXPORTER_VERSION ?= 0.19.1
REDIS_EXPORTER_VERSION ?= 1.86.0
MONGODB_EXPORTER_VERSION ?= 0.51.0

.PHONY: fetch-node-exporter
fetch-node-exporter: ## [release] 下载 node_exporter 到 bin/<os>-<arch>/node_exporter (linux-only)
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/node_exporter; \
		if [ -f $$dest ]; then \
			echo "[node_exporter] $$dest already present — skip"; \
			continue; \
		fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/node_exporter-$$os-$$arch.tar.gz; \
		url=https://github.com/prometheus/node_exporter/releases/download/v$(NODE_EXPORTER_VERSION)/node_exporter-$(NODE_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[node_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { echo "node_exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz --strip-components=1 -C $(BIN_DIR)/$$target node_exporter-$(NODE_EXPORTER_VERSION).$${os}-$${arch}/node_exporter || { echo "extract failed for $$target"; exit 1; }; \
		chmod +x $$dest; \
		rm -f $$tgz; \
		echo "[node_exporter] staged $$dest"; \
	done
	@echo "[node_exporter] note: linux-only (upstream doesn't ship darwin in releases)"

.PHONY: fetch-process-exporter
fetch-process-exporter: ## [release] 下载 process-exporter 到 bin/<os>-<arch>/process_exporter (linux-only)
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/process_exporter; \
		if [ -f $$dest ]; then \
			echo "[process_exporter] $$dest already present — skip"; \
			continue; \
		fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/process_exporter-$$os-$$arch.tar.gz; \
		url=https://github.com/ncabatoff/process-exporter/releases/download/v$(PROCESS_EXPORTER_VERSION)/process-exporter-$(PROCESS_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[process_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { echo "process-exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz --strip-components=1 -C $(BIN_DIR)/$$target process-exporter-$(PROCESS_EXPORTER_VERSION).$${os}-$${arch}/process-exporter || { echo "extract failed for $$target"; exit 1; }; \
		mv $(BIN_DIR)/$$target/process-exporter $$dest; \
		chmod +x $$dest; \
		rm -f $$tgz; \
		echo "[process_exporter] staged $$dest"; \
	done
	@echo "[process_exporter] note: linux-only"

.PHONY: fetch-db-exporters fetch-mysqld-exporter fetch-postgres-exporter fetch-redis-exporter fetch-mongodb-exporter
fetch-db-exporters: fetch-mysqld-exporter fetch-postgres-exporter fetch-redis-exporter fetch-mongodb-exporter ## [release] 下载数据库 exporter 到 bin/<os>-<arch>/ (linux-only)

fetch-mysqld-exporter: ## [release] 下载 mysqld_exporter 到 bin/<os>-<arch>/mysqld_exporter
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/mysqld_exporter; \
		if [ -f $$dest ]; then echo "[mysqld_exporter] $$dest already present — skip"; continue; fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/mysqld_exporter-$$os-$$arch.tar.gz; tmpdir=$$(mktemp -d); \
		url=https://github.com/prometheus/mysqld_exporter/releases/download/v$(MYSQLD_EXPORTER_VERSION)/mysqld_exporter-$(MYSQLD_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[mysqld_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { rm -rf $$tmpdir; echo "mysqld_exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz -C $$tmpdir || { rm -rf $$tmpdir $$tgz; echo "extract failed for $$target"; exit 1; }; \
		found=$$(find $$tmpdir -type f -name mysqld_exporter -print -quit); \
		test -n "$$found" || { rm -rf $$tmpdir $$tgz; echo "mysqld_exporter binary missing in archive for $$target"; exit 1; }; \
		install -m 0755 "$$found" $$dest; \
		rm -rf $$tmpdir $$tgz; \
		echo "[mysqld_exporter] staged $$dest"; \
	done

fetch-postgres-exporter: ## [release] 下载 postgres_exporter 到 bin/<os>-<arch>/postgres_exporter
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/postgres_exporter; \
		if [ -f $$dest ]; then echo "[postgres_exporter] $$dest already present — skip"; continue; fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/postgres_exporter-$$os-$$arch.tar.gz; tmpdir=$$(mktemp -d); \
		url=https://github.com/prometheus-community/postgres_exporter/releases/download/v$(POSTGRES_EXPORTER_VERSION)/postgres_exporter-$(POSTGRES_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[postgres_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { rm -rf $$tmpdir; echo "postgres_exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz -C $$tmpdir || { rm -rf $$tmpdir $$tgz; echo "extract failed for $$target"; exit 1; }; \
		found=$$(find $$tmpdir -type f -name postgres_exporter -print -quit); \
		test -n "$$found" || { rm -rf $$tmpdir $$tgz; echo "postgres_exporter binary missing in archive for $$target"; exit 1; }; \
		install -m 0755 "$$found" $$dest; \
		rm -rf $$tmpdir $$tgz; \
		echo "[postgres_exporter] staged $$dest"; \
	done

fetch-redis-exporter: ## [release] 下载 redis_exporter 到 bin/<os>-<arch>/redis_exporter
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/redis_exporter; \
		if [ -f $$dest ]; then echo "[redis_exporter] $$dest already present — skip"; continue; fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/redis_exporter-$$os-$$arch.tar.gz; tmpdir=$$(mktemp -d); \
		url=https://github.com/oliver006/redis_exporter/releases/download/v$(REDIS_EXPORTER_VERSION)/redis_exporter-v$(REDIS_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[redis_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { rm -rf $$tmpdir; echo "redis_exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz -C $$tmpdir || { rm -rf $$tmpdir $$tgz; echo "extract failed for $$target"; exit 1; }; \
		found=$$(find $$tmpdir -type f -name redis_exporter -print -quit); \
		test -n "$$found" || { rm -rf $$tmpdir $$tgz; echo "redis_exporter binary missing in archive for $$target"; exit 1; }; \
		install -m 0755 "$$found" $$dest; \
		rm -rf $$tmpdir $$tgz; \
		echo "[redis_exporter] staged $$dest"; \
	done

fetch-mongodb-exporter: ## [release] 下载 mongodb_exporter 到 bin/<os>-<arch>/mongodb_exporter
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		dest=$(BIN_DIR)/$$target/mongodb_exporter; \
		if [ -f $$dest ]; then echo "[mongodb_exporter] $$dest already present — skip"; continue; fi; \
		mkdir -p $(BIN_DIR)/$$target; \
		os=$${target%-*}; arch=$${target##*-}; \
		tgz=/tmp/mongodb_exporter-$$os-$$arch.tar.gz; tmpdir=$$(mktemp -d); \
		url=https://github.com/percona/mongodb_exporter/releases/download/v$(MONGODB_EXPORTER_VERSION)/mongodb_exporter-$(MONGODB_EXPORTER_VERSION).$${os}-$${arch}.tar.gz; \
		echo "[mongodb_exporter] downloading $$url"; \
		curl $(FETCH_CURL_FLAGS) -o $$tgz $$url || { rm -rf $$tmpdir; echo "mongodb_exporter download failed for $$target"; exit 1; }; \
		tar -xzf $$tgz -C $$tmpdir || { rm -rf $$tmpdir $$tgz; echo "extract failed for $$target"; exit 1; }; \
		found=$$(find $$tmpdir -type f -name mongodb_exporter -print -quit); \
		test -n "$$found" || { rm -rf $$tmpdir $$tgz; echo "mongodb_exporter binary missing in archive for $$target"; exit 1; }; \
		install -m 0755 "$$found" $$dest; \
		rm -rf $$tmpdir $$tgz; \
		echo "[mongodb_exporter] staged $$dest"; \
	done

# package deps deliberately exclude `build-linux` and `build-web`:
#   - the Compose installer pulls the published manager image at install time.
#   - build-web produces web/dist/ which docker-build-web doesn't use
#     either — the web Dockerfile runs its own `npm ci && npm run
#     build` inside the builder stage. Removing the host-side npm pass
#     saves another ~2-5 min per run.
# Run those targets manually if you need the host-side artefacts
# (e.g. for `make run-ongrid` debugging).
.PHONY: build-edge-bundle
build-edge-bundle: ## [release] 打 ADR-024 edge upgrade bundle 到 dist/out/edge-bundles/
	@mkdir -p $(OUT)/edge-bundles
	@for arch in $(EDGE_PLUGIN_ARCHES); do \
		bash dist/build-edge-bundle.sh $(VERSION) $$arch $(OUT)/edge-bundles || exit 1; \
	done

.PHONY: package-k8s-chart publish-k8s-chart test-k8s-chart test-publish-k8s-chart
package-k8s-chart: ## [dev/release] 打 Kubernetes Helm chart 到 bin/k8s/ongrid-edge.tgz
	@mkdir -p bin/k8s
	@rm -f bin/k8s/registry-setup.sh
	bash dist/package-k8s-chart.sh deploy/kubernetes/ongrid-edge $(K8S_CHART_PACKAGE) $(VERSION) $(K8S_EDGE_IMAGE_TAG)

publish-k8s-chart: package-k8s-chart ## [release] 发布 Kubernetes Helm chart 到 CNB OCI 制品库
	bash scripts/publish-helm-chart.sh \
		"$(K8S_CHART_REF)" \
		"$(K8S_CHART_VERSION)" \
		"$(K8S_CHART_PACKAGE)" \
		"$(K8S_CHART_PUSH_TARGET)" \
		"$(CNB_HELM_REGISTRY)" \
		"$(CNB_HELM_USERNAME)"

test-k8s-chart: package-k8s-chart ## [test] 校验 Kubernetes Helm Chart 的兼容、拆分、暂停与非法配置
	bash scripts/test-k8s-chart.sh deploy/kubernetes/ongrid-edge $(K8S_CHART_PACKAGE) $(K8S_EDGE_IMAGE_REF)

test-publish-k8s-chart: ## [test] 校验 Helm Chart 幂等发布
	bash scripts/test-publish-helm-chart.sh

.PHONY: fetch-embedding-model
fetch-embedding-model: ## [release] 预拉 BGE 离线嵌入模型到 .cache/（幂等；package 会把它打进 tarball）
	bash dist/fetch-embedding-model.sh

.PHONY: check-release-target package package-all test-release-package
check-release-target:
	@if [ "$(PLATFORM)" != "$(TARGET_OS)/$(TARGET_ARCH)" ]; then \
		echo "PLATFORM=$(PLATFORM) does not match TARGET_OS/TARGET_ARCH=$(TARGET_OS)/$(TARGET_ARCH)"; \
		echo "Use TARGET_ARCH=arm64 or PLATFORM=linux/arm64, but keep them consistent."; \
		exit 2; \
	fi
	@case "$(PACKAGE_TARGET)" in \
		linux-amd64|linux-arm64) ;; \
		*) echo "unsupported PACKAGE_TARGET=$(PACKAGE_TARGET); expected linux-amd64 or linux-arm64"; exit 2 ;; \
	esac
	@targets="$(PACKAGE_EDGE_TARGETS)"; \
		[ -n "$$targets" ] || { echo "PACKAGE_EDGE_TARGETS must not be empty"; exit 2; }; \
		for target in $$targets; do \
			case "$$target" in linux-amd64|linux-arm64) ;; \
				*) echo "unsupported PACKAGE_EDGE_TARGETS value: $$target"; exit 2 ;; \
			esac; \
		done

# Direct CNB Release attachments. Target-specific EDGE_PLUGIN_ARCHES makes the
# existing fetch targets populate both Linux architectures. The dependency tag
# is immutable; the publisher skips it once every expected file exists.
.PHONY: edge-deps-tag verify-edge-deps-release verify-edge-version-release build-edge-deps-attachments build-edge-version-attachments build-edge-attachments publish-edge-deps-attachments publish-edge-version-attachments publish-edge-attachments test-edge-attachments test-release-workflow
edge-deps-tag: ## [release] 打印当前不可变公共依赖 Release tag
	@printf '%s\n' "$(EDGE_DEPS_TAG)"

verify-edge-deps-release: ## [release] 校验一次性公共 Edge 依赖 Release 已完整发布
	@tmp_dir=$$(mktemp -d); trap 'rm -rf "$$tmp_dir"' EXIT; \
	files=""; for target in $(EDGE_ATTACHMENT_TARGETS); do \
		files="$$files edge-deps-$$target.tar.xz"; \
	done; \
	bash "$(CURDIR)/scripts/verify-cnb-release-attachments.sh" \
		"$(CNB_RELEASE_BASE_URL)" "$(EDGE_DEPS_TAG)" --output-dir "$$tmp_dir" $$files; \
	for target in $(EDGE_ATTACHMENT_TARGETS); do \
		bash "$(CURDIR)/deploy/install/edge/verify-edge-deps-archive.sh" \
			"$$tmp_dir/edge-deps-$$target.tar.xz" "$$target" "$(EDGE_DEPS_TAG)"; \
	done
	@echo "verified immutable Edge dependency release $(EDGE_DEPS_TAG)"

verify-edge-version-release: ## [release] 校验当前 VERSION 的 Edge Release 已完整发布
	@files=""; for target in $(EDGE_ATTACHMENT_TARGETS); do \
		files="$$files ongrid-edge-$$target-$(VERSION)"; \
	done; \
	bash "$(CURDIR)/scripts/verify-cnb-release-attachments.sh" \
		"$(CNB_RELEASE_BASE_URL)" "$(VERSION)" $$files
	@echo "verified immutable Edge release $(VERSION)"

build-edge-deps-attachments: EDGE_PLUGIN_ARCHES := $(EDGE_ATTACHMENT_TARGETS)
build-edge-deps-attachments: fetch-obi fetch-otelcol fetch-node-exporter fetch-process-exporter fetch-db-exporters ## [release] 构建一次性公共 Edge 依赖附件
	OBI_VERSION="$(OBI_VERSION)" OTELCOL_VERSION="$(OTELCOL_VERSION)" \
	NODE_EXPORTER_VERSION="$(NODE_EXPORTER_VERSION)" \
	PROCESS_EXPORTER_VERSION="$(PROCESS_EXPORTER_VERSION)" \
	MYSQLD_EXPORTER_VERSION="$(MYSQLD_EXPORTER_VERSION)" \
	POSTGRES_EXPORTER_VERSION="$(POSTGRES_EXPORTER_VERSION)" \
	REDIS_EXPORTER_VERSION="$(REDIS_EXPORTER_VERSION)" \
	MONGODB_EXPORTER_VERSION="$(MONGODB_EXPORTER_VERSION)" \
		bash dist/build-edge-attachments.sh deps "$(EDGE_DEPS_TAG)" "$(EDGE_ATTACHMENTS_OUT)" $(EDGE_ATTACHMENT_TARGETS)

build-edge-version-attachments: build-edge-linux-amd64 build-edge-linux-arm64 ## [release] 构建随 VERSION 变化的 ongrid-edge 附件
	bash dist/build-edge-attachments.sh edge "$(VERSION)" "$(EDGE_ATTACHMENTS_OUT)" $(EDGE_ATTACHMENT_TARGETS)

build-edge-attachments: build-edge-deps-attachments build-edge-version-attachments ## [release] 构建全部 CNB Edge 直链附件

publish-edge-deps-attachments: ## [release] 幂等创建并上传一次性公共依赖 Release
	@set -e; \
	if $(MAKE) --no-print-directory verify-edge-deps-release >/dev/null 2>&1; then \
		echo "CNB dependency release $(EDGE_DEPS_TAG) is complete; skip build and upload"; \
		exit 0; \
	fi; \
	$(MAKE) --no-print-directory build-edge-deps-attachments; \
	CNB_API_ENDPOINT="$(CNB_API_ENDPOINT)" \
	CNB_RELEASE_TARGET_COMMITISH="$(CNB_RELEASE_TARGET_COMMITISH)" \
		bash scripts/ensure-cnb-release.sh "$(EDGE_DEPS_TAG)" "$(CNB_REPO_SLUG)" \
		"Ongrid Edge shared dependencies" \
		"Immutable third-party Edge runtime dependencies. Source: https://github.com/ongridio/ongrid"; \
	files=""; for target in $(EDGE_ATTACHMENT_TARGETS); do \
		files="$$files $(CURDIR)/$(EDGE_ATTACHMENTS_OUT)/edge-deps-$$target.tar.xz $(CURDIR)/$(EDGE_ATTACHMENTS_OUT)/edge-deps-$$target.tar.xz.sha256"; \
	done; \
	CNB_API_ENDPOINT="$(CNB_API_ENDPOINT)" \
		bash scripts/publish-cnb-release-attachments.sh "$(EDGE_DEPS_TAG)" "$(CNB_REPO_SLUG)" "$(CNB_RELEASE_BASE_URL)" "$(CNB_ATTACHMENTS_IMAGE)" $$files

publish-edge-version-attachments: ## [release] 自动创建并上传当前 VERSION 的 ongrid-edge Release
	@set -e; \
	$(MAKE) --no-print-directory verify-edge-deps-release; \
	$(MAKE) --no-print-directory build-edge-version-attachments; \
	files=""; for target in $(EDGE_ATTACHMENT_TARGETS); do \
		files="$$files $(CURDIR)/$(EDGE_ATTACHMENTS_OUT)/ongrid-edge-$$target-$(VERSION) $(CURDIR)/$(EDGE_ATTACHMENTS_OUT)/ongrid-edge-$$target-$(VERSION).sha256"; \
	done; \
	if $(MAKE) --no-print-directory verify-edge-version-release >/dev/null 2>&1; then \
		CNB_API_ENDPOINT="$(CNB_API_ENDPOINT)" \
			bash scripts/publish-cnb-release-attachments.sh "$(VERSION)" "$(CNB_REPO_SLUG)" "$(CNB_RELEASE_BASE_URL)" "$(CNB_ATTACHMENTS_IMAGE)" $$files; \
		exit 0; \
	fi; \
	CNB_API_ENDPOINT="$(CNB_API_ENDPOINT)" \
	CNB_RELEASE_TARGET_COMMITISH="$(CNB_RELEASE_TARGET_COMMITISH)" \
		bash scripts/ensure-cnb-release.sh "$(VERSION)" "$(CNB_REPO_SLUG)" \
		"Ongrid Edge $(VERSION)" \
		"Ongrid Edge binaries for $(VERSION). Source: https://github.com/ongridio/ongrid" \
		"$(if $(findstring -,$(VERSION)),true,false)"; \
	CNB_API_ENDPOINT="$(CNB_API_ENDPOINT)" \
		bash scripts/publish-cnb-release-attachments.sh "$(VERSION)" "$(CNB_REPO_SLUG)" "$(CNB_RELEASE_BASE_URL)" "$(CNB_ATTACHMENTS_IMAGE)" $$files

publish-edge-attachments: publish-edge-deps-attachments publish-edge-version-attachments ## [release] 上传公共依赖与当前版本 Edge 附件

test-edge-attachments: ## [test] 校验附件构建、直链下载和 checksum 拒绝路径
	bash scripts/test-edge-assets.sh
	bash scripts/test-edge-assets-lib.sh
	bash scripts/test-edge-bundle.sh
	bash scripts/test-verify-cnb-release-attachments.sh
	bash scripts/test-ensure-cnb-release.sh
	bash scripts/test-publish-cnb-release-attachments.sh

test-release-workflow: ## [test] 校验 GitHub Release 必须等待 CNB Edge Release 发布
	bash scripts/test-release-workflow.sh
	bash scripts/test-fetch-obi.sh
	bash scripts/test-fetch-embedding-model.sh

# Edge binaries are no longer package prerequisites. install.sh/upgrade.sh
# download and verify CNB Release files before changing the Manager /edge tree.
#
# NB: fetch-embedding-model is intentionally NOT a dep — pulling the BGE
# model is slow/brittle over CN networks, so it stays a one-off step.
# For offline RAG (ONGRID_EMBEDDING_PROVIDER=local) run
# `make fetch-embedding-model` once before `make package`, otherwise
# dist/package.sh warns and ships a tarball without the model.
package: check-release-target ## [release] 打兼容命名的单架构安装包（安装时缓存双架构 Edge 制品）
	@if [ "$(PACKAGE_CLEAN)" = "1" ]; then rm -rf dist/stage dist/out; fi
	@mkdir -p dist/stage dist/out
	@if [ "$(ONGRID_BUNDLE_EDGE_ASSETS)" = "1" ]; then \
		$(MAKE) --no-print-directory \
			$(addprefix build-edge-,$(PACKAGE_EDGE_TARGETS)) \
			fetch-obi fetch-otelcol fetch-node-exporter fetch-process-exporter fetch-db-exporters \
			EDGE_PLUGIN_ARCHES="$(PACKAGE_EDGE_TARGETS)"; \
	fi
	PACKAGE_TARGET="$(PACKAGE_TARGET)" \
	ONGRID_EDGE_DEPS_TAG="$(EDGE_DEPS_TAG)" \
	EDGE_TARGETS="$(PACKAGE_EDGE_TARGETS)" \
		bash dist/package.sh "$(VERSION)" "$(STAGE)" "$(OUT)"
	@echo ""
	@echo "=== release artefact ==="
	@ls -lh $(OUT)/ongrid-$(VERSION)-$(PACKAGE_TARGET).tar.xz
	@if [ -f $(OUT)/ongrid-$(VERSION)-$(PACKAGE_TARGET).tar.xz.sha256 ]; then \
		cat $(OUT)/ongrid-$(VERSION)-$(PACKAGE_TARGET).tar.xz.sha256; \
	fi

package-all: ## [release] 打 amd64 + arm64 两个生产安装包到 dist/out/
	@rm -rf dist/stage dist/out
	@mkdir -p dist/stage dist/out
	@$(MAKE) --no-print-directory package TARGET_OS=linux TARGET_ARCH=amd64 PLATFORM=linux/amd64 PACKAGE_CLEAN=0
	@$(MAKE) --no-print-directory package TARGET_OS=linux TARGET_ARCH=arm64 PLATFORM=linux/arm64 PACKAGE_CLEAN=0
	@echo ""
	@echo "=== release artefacts ==="
	@ls -lh $(OUT)/ongrid-$(VERSION)-linux-amd64.tar.xz $(OUT)/ongrid-$(VERSION)-linux-arm64.tar.xz
	@for f in $(OUT)/ongrid-$(VERSION)-linux-amd64.tar.xz.sha256 $(OUT)/ongrid-$(VERSION)-linux-arm64.tar.xz.sha256; do \
		[ -f "$$f" ] && cat "$$f"; \
	done

test-release-package: ## [test] 校验安装 URL 与 Compose 发布包内容
	$(MAKE) --no-print-directory test-edge-root-install
	bash scripts/test-public-url.sh
	bash scripts/test-install-data-directories.sh
	bash scripts/test-upgrade-data-permissions.sh
	bash scripts/test-install-asset-modes.sh
	bash scripts/test-edge-upgrade-hook-guard.sh
	$(MAKE) --no-print-directory test-edge-attachments
	bash scripts/test-compose-release-package.sh
	bash scripts/test-apply-pending-upgrade.sh

.PHONY: dist-clean
dist-clean: ## [release] 清理 release 产物（dist/stage dist/out bin/<os>-*）
	rm -rf dist/stage dist/out $(BIN_DIR)/linux-* $(BIN_DIR)/darwin-* $(BIN_DIR)/windows-*

.PHONY: version-print
version-print: ## [release] 打印当前 VERSION（CI 消费用）
	@echo $(VERSION)

# ----------------------------------------------------------------------------
# clean
# ----------------------------------------------------------------------------

.PHONY: clean
clean: ## 清理构建产物
	rm -rf $(BIN_DIR) coverage.out coverage.html

.PHONY: fetch-obi
fetch-obi: ## [release] 下载并校验 Linux OBI 自动 APM 运行时
	@for target in $(EDGE_PLUGIN_ARCHES); do \
		arch=$${target#linux-}; \
		bash scripts/fetch-obi.sh "$(OBI_VERSION)" "$$arch" "$(BIN_DIR)/$$target" "$(EDGE_DEPS_TAG)" "$(CNB_RELEASE_BASE_URL)" || exit 1; \
	done

.PHONY: test-commit-policy
test-commit-policy: ## Verify PR commit policy and bot feedback
	node scripts/test-commit-policy.cjs

.PHONY: test-ci-docs-only
test-ci-docs-only: ## Verify lightweight CI routing and the required web check
	python3 scripts/test-ci-docs-only.py

.PHONY: check-issue-templates
check-issue-templates: ## Validate GitHub Issue Forms and chooser metadata
	ruby scripts/check-issue-templates.rb

# Keep the two slow DOM suites (APM and Kubernetes) on separate CI runners.
.PHONY: test-web-ci-apm
test-web-ci-apm: ## Run the serial APM frontend CI tests (requires npm ci in web)
	cd web && npm test -- --run --no-file-parallelism \
		src/api/apm.test.ts src/components/apm src/pages/Apm

.PHONY: test-web-ci-cmdb
test-web-ci-cmdb: ## Run the CMDB frontend CI tests (requires npm ci in web)
	cd web && npm test -- --run src/cmdb

.PHONY: test-web-ci-platform
test-web-ci-platform: ## Run the serial platform frontend CI tests (requires npm ci in web)
	cd web && npm test -- --run --no-file-parallelism \
		src/pages/AlertRules.test.tsx \
		src/pages/Kubernetes.test.tsx src/pages/Edges.test.tsx \
		src/pages/Dashboard.test.tsx src/pages/settings/Upgrade.test.tsx \
		src/pages/settings/LLM.test.tsx src/pages/settings/CommunicationProviders.test.tsx \
		src/components/ChatLayout.test.tsx src/components/Sidebar.test.tsx \
		src/components/icons/Provider.test.tsx src/pages/kubernetes/edgeAttachments.test.ts \
		src/pages/kubernetes/registryCommands.test.ts

.PHONY: test-agent-runtime
test-agent-runtime: ## 统一 Agent runtime 回归（tools 依赖 Linux cmdpolicy）
	go test -race ./internal/manager/biz/aiops/... ./internal/manager/biz/approval ./internal/manager/service/aiops ./internal/manager/server/aiops ./internal/manager/biz/imbridge ./internal/manager/service/imbridge ./internal/manager/service/flow ./internal/manager/biz/report ./internal/manager/biz/alert/investigator ./internal/manager/biz/marketplace ./internal/manager/biz/agenttrace ./internal/manager/service/skill ./internal/skill/... ./cmd/ongrid

.PHONY: test-rca-eval
test-rca-eval: ## RCA 案例、回放和真实运行时链路回归（无需模型密钥）
	go test -race ./tests/rcaeval

.PHONY: build-host-identity-probe
build-host-identity-probe: ## 构建 Host/Edge 隔离验收探针（不执行系统命令）
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD) -o $(BIN_DIR)/host-identity-probe ./tests/acceptance/hostidentity/probe

.PHONY: test-im-approval test-im-approval-mysql
test-im-approval: ## IM 绑定、审批回调、持久化和平台契约回归
	go test -race ./tests/imapproval ./internal/manager/biz/imbridge/... ./internal/manager/data/imbridge/store ./internal/manager/biz/approval ./internal/manager/data/approval/store ./internal/manager/server/imbridge

test-im-approval-mysql: ## 独立 MySQL 8.4 容器验证 IM 审批增量迁移与执行链路
	bash scripts/tests/im-approval-mysql.sh
