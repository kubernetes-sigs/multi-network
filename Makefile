# Copyright 2026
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

REGISTRY ?= gcr.io/k8s-staging-networking
IMAGE_NAME ?= multi-network-controller
# Platforms of the released image.
RELEASE_PLATFORMS ?= linux/amd64,linux/arm64
# buildx builder used for all builds, created if missing. It uses the host network
# so that it can push to a registry on localhost.
BUILDER ?= multi-network-builder
# Optional space-separated additional tags (e.g. "main latest").
EXTRA_TAGS ?=
# PUSH=true pushes the image to $(REGISTRY) instead of loading it into the local Docker.
PUSH ?= false
VERSION ?= $(shell git describe --dirty --tags --always 2>/dev/null)

all: verify build-image

.PHONY: verify
verify:
	hack/verify-all.sh

.PHONY: test
test:
	@mkdir -p _output
	go test $$(go list ./... | grep -v /test/) -race -count=1 -coverprofile=_output/coverage.out

.PHONY: test-e2e
test-e2e:
	go test ./test/e2e/... -v -count=1 -ginkgo.v $(E2E_ARGS)

.PHONY: test-conformance
test-conformance:
	go test ./test/conformance/... -v -count=1 -ginkgo.v $(CONFORMANCE_ARGS)

.PHONY: install-crds
install-crds:
	@go mod download sigs.k8s.io/multi-network-api
	@API_DIR=$$(go list -m -f '{{.Dir}}' sigs.k8s.io/multi-network-api); \
	if [ -z "$$API_DIR" ] || [ ! -d "$$API_DIR/deployment" ]; then \
		echo "failed to find CRD deployment directory for sigs.k8s.io/multi-network-api" >&2; \
		exit 1; \
	fi; \
	kubectl apply -f "$${API_DIR}/deployment"

ifeq ($(PUSH),true)
IMAGE_REPO = $(REGISTRY)/$(IMAGE_NAME)
PLATFORMS ?= $(RELEASE_PLATFORMS)
# What to do with the built image. Set it empty to only check that the image builds.
BUILD_OUTPUT ?= --push
else
IMAGE_REPO = $(IMAGE_NAME)
# Local builds target the local platform only: a multi-arch image cannot be
# loaded into Docker from the builder.
PLATFORMS ?=
BUILD_OUTPUT ?= --load
endif

# Builds the image, then loads it locally or pushes it to the registry (PUSH=true).
.PHONY: build-image
build-image:
	docker buildx inspect $(BUILDER) >/dev/null 2>&1 || docker buildx create --name $(BUILDER) --driver-opt network=host
	docker buildx build \
		--builder $(BUILDER) \
		$(if $(PLATFORMS),--platform $(PLATFORMS)) \
		-f ./build/$(IMAGE_NAME)/Dockerfile \
		$(foreach tag,$(VERSION) $(EXTRA_TAGS),-t $(IMAGE_REPO):$(tag)) \
		$(BUILD_OUTPUT) .
