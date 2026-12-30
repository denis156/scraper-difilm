.PHONY: run build build-linux build-linux-arm64 test vet fmt tidy

BINARY := scraper-difilm
LDFLAGS := -s -w

run:
	go run ./cmd/server

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY) ./cmd/server

# Debian 12 VPS (x86_64)
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY)-linux-amd64 ./cmd/server

# ARM64 VPS (e.g. Ampere / Oracle free tier)
build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY)-linux-arm64 ./cmd/server

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

tidy:
	go mod tidy
