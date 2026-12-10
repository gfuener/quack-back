VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test install clean

build:
	go build -ldflags "$(LDFLAGS)" -o bin/quackback ./cmd/quackback

test:
	go vet ./...
	go test ./...

install:
	go install -ldflags "$(LDFLAGS)" ./cmd/quackback

clean:
	rm -rf bin dist
