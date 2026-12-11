VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test linux clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/slidecensus ./cmd/slidecensus

test:
	go vet ./...
	go test -race ./...

# Static binary for storage/compute nodes.
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/slidecensus-linux-amd64 ./cmd/slidecensus
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/slidecensus-linux-arm64 ./cmd/slidecensus

clean:
	rm -rf bin
