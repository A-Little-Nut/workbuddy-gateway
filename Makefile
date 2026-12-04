GO    ?= go
BIN   ?= bin/wb2api
IMAGE ?= workbuddy-gateway:local

.PHONY: all build generate check-generated test vet fmt run image clean

all: build

TEMPL ?= $(shell go env GOPATH)/bin/templ
TMPDIR ?= /tmp

generate:
	$(TEMPL) generate

# Regenerate and fail when a *.templ edit was never turned into its *_templ.go.
# CI runs this; locally it is the check to run before committing a template.
check-generated:
	@find internal -name '*_templ.go' | sort | xargs sha256sum > $(TMPDIR)/templ.before
	@$(TEMPL) generate
	@find internal -name '*_templ.go' | sort | xargs sha256sum > $(TMPDIR)/templ.after
	@diff -u $(TMPDIR)/templ.before $(TMPDIR)/templ.after || \
		{ echo "generated code is stale: run 'make generate' and commit the *_templ.go files"; exit 1; }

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
