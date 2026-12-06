.PHONY: all build-hub build-hub-pi run-hub build-stub build-orbit-pi test clean run-stub

STUB_NAME=bin/nexus-stub

all: build-hub build-stub

# The board's hub (pkg/hub). WEB: the dashboard's device build
# (nexus-dashboard: npx vite build --mode device).
WEB ?= ../nexus-dashboard/dist

build-hub:
	@mkdir -p bin
	go build -o bin/nexus-hub ./cmd/nexus-hub

# The hub needs cgo (Opus): built with zig against the Pi's libopus.
build-hub-pi:
	scripts/build-hub-pi.sh

run-hub: build-hub
	./bin/nexus-hub --web $(WEB)

build-stub:
	@mkdir -p bin
	go build -o $(STUB_NAME) ./cmd/dev/nexus-stub

# Orbit is in Rust (orbit/): the Pi's static ARM binary (needs zig).
build-orbit-pi:
	cd orbit && scripts/build-pi.sh

test:
	go test -v ./...

run-stub: build-stub
	./$(STUB_NAME)

clean:
	rm -rf bin/
