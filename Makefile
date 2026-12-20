PROJECT := omni-infra-provider-vsphere
GO ?= go
CONTAINER_ENGINE ?= docker
IMAGE ?=
IMAGE_SOURCE ?=
# Release tags are vMAJOR.MINOR.PATCH; untagged commits get git describe's suffix.
GIT_VERSION := $(patsubst v%,%,$(shell git describe --tags --match 'v[0-9]*' 2>/dev/null))
IMAGE_VERSION ?= $(or $(GIT_VERSION),dev)
IMAGE_REVISION ?=
BUILD_ARGS ?=
PROTOC ?= protoc
PROTOC_GEN_GO_VERSION ?= $(shell $(GO) list -m -f '{{.Version}}' google.golang.org/protobuf)
VTPROTOBUF_VERSION ?= $(shell $(GO) list -m -f '{{.Version}}' github.com/planetscale/vtprotobuf)

.PHONY: all build image generate
all: build

build:
	CGO_ENABLED=0 $(GO) build -mod=readonly -trimpath \
		-ldflags "-X github.com/xerxist/omni-infra-provider-vsphere/internal/pkg/buildinfo.Version=$(IMAGE_VERSION)" \
		-o _out/$(PROJECT) ./cmd/omni-infra-provider-vsphere

# Explicit manual target only. Registry/image metadata comes from the caller/CI.
image:
	@test -n "$(IMAGE)" || { echo 'Set IMAGE to your registry/repository/tag'; exit 1; }
	$(CONTAINER_ENGINE) build --build-arg IMAGE_SOURCE="$(IMAGE_SOURCE)" \
		--build-arg IMAGE_VERSION="$(IMAGE_VERSION)" --build-arg IMAGE_REVISION="$(IMAGE_REVISION)" \
		$(BUILD_ARGS) -t "$(IMAGE)" .

generate:
	$(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	$(GO) install github.com/planetscale/vtprotobuf/cmd/protoc-gen-go-vtproto@$(VTPROTOBUF_VERSION)
	$(PROTOC) -I=api --go_out=paths=source_relative:api \
		--go-vtproto_out=paths=source_relative:api \
		--go-vtproto_opt=features=marshal+unmarshal+size+equal+clone \
		api/specs/specs.proto
