# Nexus Monorepo

Private monorepo containing all host-side software for the Nexus ecosystem (running on PC, Raspberry Pi, and servers).

> **Note on Firmware**: The ESP32-S3 firmware resides in the separate `waveshare` repository and communicates with this host stack over WebSockets and HTTP.

---

## 1. Repository Layout

```
nexus/
├── go.mod                      # Single Go module ("nexus")
├── go.sum
├── cmd/
│   ├── nexus-hub/              # Hub daemon: multi-device mesh coordinator & bridge
│   ├── orbit/                  # Orbit daemon: satellite player (mpv, or native WebM/Opus)
│   ├── nexus-mcp/              # Standalone MCP server (HTTP/SSE)
│   ├── nexus-pet/              # Coding agents' bridge to the hub's room tools (Pluto)
│   ├── mcpcheck/               # CLI utility to verify MCP servers & list tools
│   └── nexus-stub/             # Mock edge stub for hub testing
├── pkg/
│   ├── hub/                    # Hub core: edge sessions, audio relay, browser proxy
│   ├── coordinator/            # Orbit coordinator: state machine & reconnect logic
│   ├── audio/                  # Orbit's players (mpv, native) and volume control
│   ├── transport/              # WebSocket client transport & pingers
│   ├── protocol/               # Binary & JSON message protocol definitions
│   ├── webm/                   # WebM/Opus reader (native player)
│   ├── opus/                   # libopus decoder (needs cgo)
│   ├── bluetooth/              # Orbit's Bluetooth handling and HTTP API
│   ├── pluto/                  # Pluto agent bridge, shared parts
│   ├── resolver/               # Pluggable audio URL resolver (direct vs invidious)
│   └── tools/                  # Nexus MCP tool implementations & registry
├── config/                     # Orbit's configuration
├── orbit/                      # Orbit rewritten in Rust (in progress)
├── plugins/                    # Coding-agent plugins for Pluto
├── packaging/                  # systemd units and nginx config
├── web/                        # NPM workspace for frontend apps and libraries
│   ├── package.json            # Workspace root ("workspaces": ["packages/*", "apps/*"])
│   ├── packages/
│   │   └── ui/                 # @nexus/ui: shared components, formatters, and clients
│   └── apps/
│       ├── device/             # Device dashboard (waveshare-studio; bundled to ESP)
│       └── hub/                # Hub management web app (edges overview & telemetry)
├── docs/
│   └── PROTOCOL.md             # Edge-to-hub WebSocket & binary protocol specification
├── DESIGN.md                   # Orbit satellite architecture & design specification
└── scripts/
    └── nexus-mcp/              # Deployment and utility scripts
```

---

## 2. Building Go Binaries

All Go components build from the root of the repository. The hub, and Orbit's
native player, need cgo and libopus:

```bash
# Build Hub
go build -o bin/nexus-hub ./cmd/nexus-hub

# Build Orbit Satellite
go build -o bin/orbit ./cmd/orbit

# Build Standalone Nexus MCP Server
go build -o bin/nexus-mcp ./cmd/nexus-mcp

# Build MCP verification tool
go build -o bin/mcpcheck ./cmd/mcpcheck
```

> **Known problem:** `make build-hub-pi` and `make build-arm64` turn cgo off.
> The hub then fails to compile, and Orbit builds without Opus decoding, so its
> native player can't play.

### Running Tests
```bash
go test -count=1 ./...
```

---

## Orbit in Rust (`orbit/`)

A rewrite of Orbit for how it runs on the Pi: native player, hub mode only,
same flags. Works end to end (tried on the Pi); the Go Orbit is still the
deployed one until the switch-over. Plan:
[`docs/plans/orbit-rust.md`](docs/plans/orbit-rust.md).

```bash
cd orbit
cargo test
scripts/build-pi.sh    # the Pi's static ARM binary (needs zig)
```

---

## 3. Web Workspace (`web/`)

Frontend packages and applications are managed in an npm workspace.

### Prerequisites
```bash
nvm use node
```

### Install Dependencies
From the repository root:
```bash
cd web
npm install
```

### Building Applications
- **Device App (`web/apps/device`)**:
  A copy of the device dashboard. Development happens in the separate
  `nexus-dashboard` repository.
  ```bash
  cd web/apps/device
  npm run build
  ```
  *Bundle output:* Serves from `web/apps/device/dist`. Kept extremely lightweight (~414 KB) to fit flash constraints when bundled into `nexus-web.bin`.
  *Schema Generator:* `npm run ndb` references `../../../../waveshare/schema/db` to re-generate binary database schemas.

- **Hub App (`web/apps/hub`)**:
  Single-page status viewer that connects to `/hub/status` and displays connected edges and active board telemetry.
  ```bash
  cd web/apps/hub
  npm run build
  ```

---

## 4. `nexus-mcp` Dual Operating Modes

The tools package (`pkg/tools`) supports two operational modes:

1. **In-Process Library (`pkg/tools`)**:
   Used directly by `nexus-hub` via the `--local-tools` flag. The hub executes tools (weather, news, music lookups, web search) in-process with zero IPC overhead.

2. **Standalone Server (`cmd/nexus-mcp`)**:
   An MCP-compliant HTTP/SSE server that external assistants or remote boards can connect to.
   ```bash
   export NEXUS_MCP_TOKEN="your-token"
   ./bin/nexus-mcp -port 8382
   ```

---

## 5. Serving Web UI via Hub

`nexus-hub` supports serving static web interfaces using the `--web` flag:

```bash
# The device dashboard, from the nexus-dashboard repository
# (built there with: npx vite build --mode device)
./bin/nexus-hub --web ../nexus-dashboard/dist

# Future: serve the multi-edge hub management dashboard
./bin/nexus-hub --web web/apps/hub/dist
```
*(Embedded binary assets via `go:embed` will be introduced in a future release).*
