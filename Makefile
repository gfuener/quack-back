VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test install clean release-mac

build:
	go build -ldflags "$(LDFLAGS)" -o bin/quackback ./cmd/quackback

test:
	go vet ./...
	go test ./...

install:
	go install -ldflags "$(LDFLAGS)" ./cmd/quackback

clean:
	rm -rf bin dist

# Finish a release on a Mac after the release workflow has drafted it:
#   make release-mac VERSION=v0.3.0
release-mac:
	scripts/release-mac.sh $(VERSION)
