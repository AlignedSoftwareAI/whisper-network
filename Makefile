.PHONY: test test-race cover fuzz image image-server
ifeq ($(shell go env GOOS),windows)
EXE=.exe
else
EXE=
endif

DIST=dist
BINDIR=.

BASENAME=$(notdir $(shell pwd))
PROGRAM=$(BINDIR)/$(BASENAME)$(EXE)
LAST_RELEASE=

REPO=$(shell go list | head -n 1)
IMAGE=$(BASENAME)
VERSION ?= $(shell ./utils/version.sh)
GO_VERSION ?= $(shell grep '^go ' go.mod | awk '{print $$2}')
DOCKER=docker
PACKAGE=$(DIST)/$(basename $(notdir $(PROGRAM)))-$(shell go env GOOS)-$(shell go env GOARCH).zip


.PHONY: $(PROGRAM)

all: $(PROGRAM)

compile: $(PROGRAM)

$(PROGRAM): $(BINDIR)
	mkdir -p $(dir $@)
	go build -ldflags="-X '$(REPO)/program.Version=${VERSION}'" -o $(PROGRAM)

package: $(PACKAGE)

$(PACKAGE): $(PROGRAM)

# These next 2 recipes know how to make .zip and .tar files, which are used implicitly in making the package
%.zip:
	mkdir $(dir $@)
	zip -j $@ $?

%.tar.gz %.tgz:
	mkdir $(dir $@)
	tar -czf $@ -C $(dir $<) $(notdir $<)



install:
	go install -ldflags="-X '$(REPO)/program.Version=${VERSION}'"


# `image` builds the full worker image (it can also run `server`).
# `image-server` builds the minimal distroless server-only image.
image:
	$(DOCKER) build --target worker --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) -t $(IMAGE) .

image-server:
	$(DOCKER) build --target server --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) -t $(IMAGE)-server .

test:
	go test ./...

test-race:
	go test -race ./...

cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

# Short fuzz pass over the hostile-input parsers.
fuzz:
	go test ./internal/media -run=^$$ -fuzz=FuzzWAV -fuzztime=30s
	go test ./internal/media -run=^$$ -fuzz=FuzzFLAC -fuzztime=30s
	go test ./internal/auth -run=^$$ -fuzz=FuzzParseToken -fuzztime=15s

vet:
	go vet ./...

changelog: CHANGELOG.md
CHANGELOG.md: .chglog/config.yml
	git chglog $(LAST_RELEASE) >$@

.chglog/config.yml: go.mod
	sed -i.bak -e "s|repository_url:.*|repository_url: https://$(REPO)|" $@

hooks: .git/hooks/pre-commit

.git/hooks/pre-commit: .pre-commit-config.yaml
	pre-commit install
	pre-commit install --hook-type commit-msg


info::
	@echo BASENAME=$(BASENAME)
	@echo PROGRAM=$(PROGRAM)
	@echo IMAGE=$(IMAGE)


update-repo:
	./utils/update-repo.sh $(NEWREPO)

tools:
	go install honnef.co/go/tools/cmd/staticcheck@latest
	go install github.com/go-critic/go-critic/cmd/gocritic@latest
	go install github.com/securego/gosec/v2/cmd/gosec@latest

# Real-engine integration test (internal/e2e/integration_test.go): server and
# worker containers from INTEGRATION_IMAGE running this tree's binary, real
# whisper-cli and ffmpeg, tiny.en and jfk.wav from .cache/models/. Builds the
# image first if it is missing, and fetches the inputs (sha256-checked) if they
# are missing. jfk.wav is pinned to the Dockerfile's WHISPER_COMMIT.
INTEGRATION_IMAGE ?= whisper-network:dev
IT_MODELS := .cache/models
IT_WHISPER_COMMIT := $(shell sed -n "s/^ARG WHISPER_COMMIT=//p" Dockerfile)
IT_TINY_URL := https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-tiny.en.bin
IT_TINY_SHA := 921e4cf8686fdd993dcd081a5da5b6c365bfde1162e72b08d75ac75289920b1f
IT_JFK_URL := https://raw.githubusercontent.com/ggml-org/whisper.cpp/$(IT_WHISPER_COMMIT)/samples/jfk.wav
IT_JFK_SHA := 59dfb9a4acb36fe2a2affc14bacbee2920ff435cb13cc314a08c13f66ba7860e

# fetch-verified URL SHA256 DEST: download to a temp file, check, then move.
define fetch-verified
	@mkdir -p $(dir $(3))
	curl -fsSL --retry 3 -o $(3).part $(1)
	echo "$(2)  $(3).part" | sha256sum -c -
	mv $(3).part $(3)
endef

$(IT_MODELS)/ggml-tiny.en.bin:
	$(call fetch-verified,$(IT_TINY_URL),$(IT_TINY_SHA),$@)

$(IT_MODELS)/jfk.wav:
	$(call fetch-verified,$(IT_JFK_URL),$(IT_JFK_SHA),$@)

.PHONY: integration-inputs
integration-inputs: $(IT_MODELS)/ggml-tiny.en.bin $(IT_MODELS)/jfk.wav

.PHONY: integration
integration: integration-inputs
	$(DOCKER) image inspect $(INTEGRATION_IMAGE) >/dev/null 2>&1 || $(MAKE) image IMAGE=$(INTEGRATION_IMAGE)
	WN_IT_IMAGE=$(INTEGRATION_IMAGE) go test -tags integration -run TestIntegration -count=1 -v -timeout 15m ./internal/e2e/
