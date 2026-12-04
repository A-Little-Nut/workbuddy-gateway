GO    ?= go
BIN   ?= bin/wb2api
IMAGE ?= workbuddy-gateway:local

.PHONY: all build generate check-generated test vet fmt run image clean

all: build

TEMPL ?= $(shell go env GOPATH)/bin/templ

generate:
	$(TEMPL) generate

# Regenerate and fail when a *.templ edit was never turned into its *_templ.go.
# CI runs this; locally it is the check to run before committing a template.
check-generated: generate
	git diff --exit-code

build: generate
	$(GO) build -trimpath -ldflags "-X git.nite07.com/nite/workbuddy-gateway/internal/version.Version=$$(git describe --tags --always --dirty 2>/dev/null || echo dev)" -o $(BIN) ./cmd/wb2api

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w $$(git ls-files '*.go')

run:
	$(GO) run ./cmd/wb2api

image:
	docker build -t $(IMAGE) .

clean:
	rm -rf bin
