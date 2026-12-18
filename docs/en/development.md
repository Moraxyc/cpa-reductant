# Development

**English** | [简体中文](../zh/development.md)

## Layout

`cpa-reductant` compiles to a Go C-ABI shared library (`-buildmode=c-shared`) loaded by CLIProxyAPI:

- `sources.json` — pinned `yetone/magpie` and `router-for-me/CLIProxyAPI` versions, revisions, and Nix hashes.
- `patches/magpie/` — patches exposing Magpie's `pkg/redact` and `pkg/guard` under `.cache/magpie/` (referenced via `go.mod` `replace`).
- `cmd/plugin/` — CPA plugin entry points: `main.go` + `abi.h`/`abi.c` speak ABI 1 (`cliproxy_plugin_init`), `v2.go` exports ABI 2 (`cliproxy_plugin_init_v2`) over `sdk/pluginabi/v2/native`. The host picks ABI 2 when that symbol exists and falls back to ABI 1 otherwise.
- `internal/config/` — YAML parsing, validation, policy merging, and model/protocol routing.
- `internal/engine/` — redaction/restoration, local/HTTP NER scheduling & caching, `CallerScope` isolation, webhook alerts, metrics, downloader, and debug capture.
- `internal/adapter/` — CPA lifecycle, native interceptors (non-streaming), `model_router` + streaming executor (SSE), and management UI/API.
- `scripts/` — `prepare.sh` (fetch & patch `.cache/magpie`) and `build.sh` (build `dist/cpa-reductant.so`).
- `test/` — end-to-end smoke tests against `cliproxyapi` and `httptest` mocks.
- `flake.nix`, `dev/`, `nix/` — Nix builds, `treefmt`, Zig CC cross-compilation, and smoke checks.
- `.github/workflows/`, `cliff.toml` — CI, release packaging, changelog config, and upstream watch.

## Building

### Nix

`nix develop` links the patched Magpie tree to `.cache/magpie` via `shellHook`:

```sh
nix develop --accept-flake-config
nix build --accept-flake-config         # Current platform
nix flake check --print-build-logs      # Unit tests, smoke test, portable builds
nix fmt                                 # gofmt + nixfmt
```

Portable cross-builds from Linux (Zig CC): `nix build .#portable-{linux,windows}-{amd64,arm64}`.

Binary cache: `https://nix-cache.qaq.li/cpa-reductant` (`cpa-reductant:MMH53Hi2EWPzqIR73luxnwvuK/+Mixft1TToFSSILZo=`).

### Without Nix

Requires Go `1.26.10+`, a C compiler (`gcc`/`clang`), `curl`, `tar`, and `git` (optional: `jq`).

```sh
bash scripts/build.sh                   # Runs scripts/prepare.sh, injects VERSION, writes dist/cpa-reductant.so
```

`prepare.sh` env overrides: `MAGPIE_PATCHED_SRC` (symlink pre-patched directory) or `MAGPIE_SOURCE_CACHE` (local unpatched checkout).

## Testing & Benchmarks

```sh
go test -race ./internal/...
go test -run='^$' -bench=. -benchmem ./internal/engine ./internal/adapter
CPA_BIN=/path/to/cliproxyapi go test -v ./test/...
```

Set `CPA_PLUGIN_PATH` to reuse an existing shared library in `test/smoke_test.go`.

## CI & Releases

- `ci.yml` — `nix flake check`, Linux/Windows portable builds, non-Nix `scripts/build.sh` + `go vet`, and macOS (`amd64`/`arm64`) unit tests + `.dylib` builds.
- `upstream-watch.yml` — runs Mon/Thu (or manually) to track `yetone/magpie` and `router-for-me/CLIProxyAPI`, test `patches/magpie/*.patch`, and run `nix flake check` against latest `nixpkgs` `cliproxyapi`; manages the `upstream-sync` issue.
- `release.yml` — triggered by `v*` tags matching `VERSION`; publishes 6 platform zips and `checksums.txt` to GitHub Releases.

## Upstream Upgrades

### Magpie (`yetone/magpie`)

1. Update `magpie` (`version`, `rev`, `hash`) in `sources.json`.
2. Remove `.cache/magpie` and run `bash scripts/prepare.sh`; regenerate `patches/magpie/*.patch` if patches conflict.
3. Check upstream `internal/redact` (`Options`, `Categories`) and `internal/pii/guard` (`PinnedFiles` / revision) for changes to sync into `internal/config/` and `internal/engine/`.
4. If `go.mod`/`go.sum` changed, update `vendorHash` in `nix/package.nix`, then run `nix flake check --print-build-logs`.

### CPA (`router-for-me/CLIProxyAPI`)

1. Run `bash scripts/prepare.sh`.
2. Run `go get github.com/router-for-me/CLIProxyAPI/v8@<tag> && go mod tidy`.
3. Sync protocol changes (`sdk/translator`, `internal/constant`) into `internal/config/config.go` and `internal/adapter/cpa.go`, and check `sdk/pluginabi`, `sdk/pluginapi`, and `sdk/cliproxy/executor` for ABI changes.
4. Update `cliproxyapi` (`version`, `rev`, `hash`, `vendorHash`) in `sources.json` and `vendorHash` in `nix/package.nix`, then run `nix flake check --print-build-logs`.
