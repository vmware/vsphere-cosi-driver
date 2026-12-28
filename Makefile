# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

all: build

BUILD_OUT ?= .build
BIN_OUT ?= $(BUILD_OUT)/bin

GOOS ?= linux
GOARCH ?= amd64
BASE_IMAGE ?= photon:5.0
DEV_IMAGE ?= vsphere-cosi:dev
DOCKER ?= docker
BUILDX_PROGRESS ?= auto

LDFLAGS := -extldflags "-static" -w -s

COSI_BIN_NAME := vsphere-cosi
COSI_BIN := $(BIN_OUT)/$(COSI_BIN_NAME).$(GOOS)_$(GOARCH)
CONTROLLER_GEN_VERSION ?= v0.19.0
CONTROLLER_GEN := $(BIN_OUT)/controller-gen
COSI_BIN_FILE := $(notdir $(COSI_BIN))
COSI_VKS_BIN_NAME := vsphere-cosi-vks
COSI_VKS_BIN := $(BIN_OUT)/$(COSI_VKS_BIN_NAME).$(GOOS)_$(GOARCH)

.PHONY: build
build:
	@printf '\n\033[1;36m▶ Host build\033[0m\n'
	@printf '  platform: %s/%s\n' '$(GOOS)' '$(GOARCH)'
	@printf '  output:   %s\n' '$(COSI_BIN)'
	@mkdir -p '$(BIN_OUT)'
	@CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -ldflags '$(LDFLAGS)' -o $(COSI_BIN) ./cmd/$(COSI_BIN_NAME)
	@printf '\033[1;32m✔ Binary ready\033[0m  %s\n' '$(COSI_BIN)'

# The driver that runs in a VKS cluster.
.PHONY: build-vks
build-vks:
	@printf '\n\033[1;36m▶ Host build (VKS)\033[0m\n'
	@printf '  platform: %s/%s\n' '$(GOOS)' '$(GOARCH)'
	@printf '  output:   %s\n' '$(COSI_VKS_BIN)'
	@mkdir -p '$(BIN_OUT)'
	@CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -ldflags '$(LDFLAGS)' -o $(COSI_VKS_BIN) ./cmd/$(COSI_VKS_BIN_NAME)
	@printf '\033[1;32m✔ Binary ready\033[0m  %s\n' '$(COSI_VKS_BIN)'

.PHONY: generate generate-crd
generate: generate-crd

generate-crd: $(CONTROLLER_GEN)
	@'$(CONTROLLER_GEN)' object:headerFile=hack/boilerplate.go.txt,year=2026 paths=./pkg/apis/objectstoreaccesspolicy/...
	@'$(CONTROLLER_GEN)' crd paths=./pkg/apis/objectstoreaccesspolicy/... output:crd:dir=./pkg/apis/objectstoreaccesspolicy/config
	@printf '\033[1;32m✔ ObjectStoreAccessPolicy API and CRD generated\033[0m\n'

$(CONTROLLER_GEN):
	@mkdir -p '$(BIN_OUT)'
	@GOBIN='$(abspath $(BIN_OUT))' go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

# Build the binary on the host and only assemble the runtime image in Docker. This keeps Go's
# module and compiler caches on the host instead of repopulating them in a container build.
.PHONY: dev-image
dev-image: build
	@test "$(GOOS)" = linux || (echo "dev-image requires GOOS=linux" >&2; exit 1)
	@printf '\n\033[1;36m▶ Docker assembly\033[0m\n'
	@printf '  image:    %s\n' '$(DEV_IMAGE)'
	@printf '  platform: linux/%s\n' '$(GOARCH)'
	@printf '  base:     %s\n' '$(BASE_IMAGE)'
	@printf '  mode:     host binary + cached runtime image (no Go module download)\n'
	@$(DOCKER) buildx build --load --progress=$(BUILDX_PROGRESS) --platform linux/$(GOARCH) \
		--file images/driver/Dockerfile.dev \
		--build-arg BASE_IMAGE=$(BASE_IMAGE) \
		--build-arg BINARY=$(COSI_BIN_FILE) \
		--tag $(DEV_IMAGE) \
		$(BIN_OUT)
	@image_id=$$($(DOCKER) image inspect --format '{{.Id}}' '$(DEV_IMAGE)'); \
		image_platform=$$($(DOCKER) image inspect --format '{{.Os}}/{{.Architecture}}' '$(DEV_IMAGE)'); \
		printf '\n\033[1;32m✔ Dev image ready\033[0m\n  image:    %s\n  platform: %s\n  image ID: %s\n' \
			'$(DEV_IMAGE)' "$$image_platform" "$$image_id"

# Python e2e suite (pip install -r test/e2e/requirements.txt once). Pass pytest arguments
# with ARGS, e.g. make test-e2e ARGS="-k name", and pick a config with CONFIG.
CONFIG ?= test/e2e/config/config.yaml
PRECHECK_ARGS ?=

.PHONY: test-e2e test-e2e-precheck test-e2e-unit
test-e2e: test-e2e-precheck
	pytest test/e2e --ignore=test/e2e/unit --config $(CONFIG) $(PRECHECK_ARGS) $(ARGS)

test-e2e-precheck:
	pytest test/e2e/test_prerequisites.py --config $(CONFIG) $(PRECHECK_ARGS)

# The suite's own tests; no cluster needed.
test-e2e-unit:
	pytest test/e2e/unit -m unit $(ARGS)

# Deploy the Supervisor layout (driver, upstream COSI, MinIO) to a local kind cluster; see
# hack/deploy-kind-cluster.sh -h. Extra flags: make local-dev ARGS="-c other".
.PHONY: local-dev local-dev-teardown
local-dev:
	hack/deploy-kind-cluster.sh $(ARGS)

local-dev-teardown:
	hack/deploy-kind-cluster.sh -t $(ARGS)

.PHONY: clean
clean:
	rm -rf $(BIN_OUT)/*

.PHONY: check fmt vet boilerplate
check: fmt vet boilerplate

fmt:
	hack/check-format.sh

vet:
	hack/check-vet.sh

boilerplate:
	hack/check-boilerplate.sh

.PHONY: images
images:
	hack/release.sh
