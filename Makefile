.PHONY: all build build-release test vet clean

all: vet build test

build:
	mkdir -p dist/bin
	CGO_ENABLED=0 GOWORK=off go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -buildid=" -o dist/bin/hyg ./cmd/hyg

build-release:
	node scripts/build-release.mjs

vet:
	go vet ./...

test:
	go test -race ./...

clean:
	rm -rf dist
