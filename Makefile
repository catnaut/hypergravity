.PHONY: all build build-release build-env-apple test vet clean

all: vet build test

build:
	mkdir -p dist/bin
	CGO_ENABLED=0 GOWORK=off go build -mod=readonly -buildvcs=false -trimpath -ldflags="-s -w -buildid=" -o dist/bin/hyg ./tools/cmd/hyg

build-release:
	node scripts/build-release.mjs

build-env-apple:
	mkdir -p dist/bin
	swift build --package-path env/apple -c release
	cp env/apple/.build/release/hyg-env-apple dist/bin/hyg-env-apple
	codesign --force --sign - --timestamp=none --entitlements=env/apple/signing/vz.entitlements dist/bin/hyg-env-apple

vet:
	go vet ./...

test:
	go test -race ./...

clean:
	rm -rf dist env/apple/.build
