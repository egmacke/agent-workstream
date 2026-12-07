BINARY  := agent-workstream
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

# sha256sum on Linux, shasum on macOS; both print "<digest>  <name>", which
# install.sh and agent-workstream upgrade parse.
SHA256 := $(shell command -v sha256sum >/dev/null 2>&1 && echo sha256sum || echo 'shasum -a 256')

.PHONY: build install test vet lint clean dist

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/agent-workstream

# Builds from this checkout and installs the user service.
install:
	./scripts/install.sh

test:
	go test ./... -count=1

vet:
	go vet ./...

lint: vet
	@test -z "$$(gofmt -l cmd internal)" || { echo "gofmt needed:"; gofmt -l cmd internal; exit 1; }
	@for f in internal/web/static/*.js bridge/bridge.mjs; do node --check "$$f" || exit 1; done
	@sh -n install.sh && bash -n scripts/install.sh && bash -n scripts/uninstall.sh
	@if command -v shellcheck >/dev/null 2>&1; then shellcheck install.sh scripts/install.sh scripts/uninstall.sh; \
	else echo "shellcheck not installed; skipping"; fi

clean:
	rm -rf bin dist

# dist builds one archive per platform. Each holds the binary at its root plus
# everything scripts/install.sh needs, laid out as in the repository.
#
# The archive names are a published interface: install.sh, agent-workstream
# upgrade and SSH-host provisioning all build them from the tag and platform.
dist: clean
	@mkdir -p dist
	@for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; d=dist/pkg_$${os}_$${arch}; \
		echo "building $$os/$$arch"; \
		mkdir -p $$d/bridge $$d/deploy $$d/scripts; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o $$d/$(BINARY) ./cmd/agent-workstream || exit 1; \
		cp bridge/bridge.mjs bridge/package.json bridge/package-lock.json $$d/bridge/; \
		cp deploy/agent-workstream.service $$d/deploy/; \
		cp scripts/install.sh scripts/uninstall.sh $$d/scripts/; \
		cp README.md CHANGELOG.md $$d/ 2>/dev/null || cp README.md $$d/; \
		tar -czf dist/$(BINARY)_$(VERSION)_$${os}_$${arch}.tar.gz -C $$d .; \
		rm -rf $$d; \
	done
	@cd dist && $(SHA256) *.tar.gz > checksums.txt
	@ls -l dist
