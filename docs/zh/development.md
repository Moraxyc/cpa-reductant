# 开发指南

[English](../en/development.md) | **简体中文**

## 目录结构

`cpa-reductant` 编译为 Go C-ABI 动态库（`-buildmode=c-shared`）供 CLIProxyAPI 加载：

- `sources.json` — 锁定 `yetone/magpie` 与 `router-for-me/CLIProxyAPI` 的版本、commit 与 Nix hash。
- `patches/magpie/` — 将 Magpie 的 `pkg/redact` 与 `pkg/guard` 导出到 `.cache/magpie/` 的补丁（通过 `go.mod` `replace` 引入）。
- `cmd/plugin/` — CPA 插件入口：`main.go` 与 `abi.h`/`abi.c` 实现 ABI 1（`cliproxy_plugin_init`），`v2.go` 通过 `sdk/pluginabi/v2/native` 导出 ABI 2（`cliproxy_plugin_init_v2`）。宿主发现该符号时使用 ABI 2，否则回退到 ABI 1。
- `internal/config/` — YAML 解析、校验、策略合并与模型/协议路由。
- `internal/engine/` — 脱敏/还原、本地与 HTTP NER 调度缓存、`CallerScope` 隔离、Webhook 告警、指标、权重下载与调试抓包。
- `internal/adapter/` — CPA 生命周期、原生 interceptor（非流式）、`model_router` + 流式 executor（SSE）与管理面板/接口。
- `scripts/` — `prepare.sh`（拉取并 patch `.cache/magpie`）与 `build.sh`（编译 `dist/cpa-reductant.so`）。
- `test/` — 基于 `cliproxyapi` 与 `httptest` mock 的端到端冒烟测试。
- `flake.nix`、`dev/`、`nix/` — Nix 构建、`treefmt`、Zig CC 交叉编译与冒烟检查。
- `.github/workflows/`、`cliff.toml` — CI、发布打包、changelog 配置与上游巡检。

## 构建

### Nix

`nix develop` 通过 `shellHook` 自动将已打补丁的 Magpie 软链到 `.cache/magpie`：

```sh
nix develop --accept-flake-config
nix build --accept-flake-config         # 构建当前平台
nix flake check --print-build-logs      # 单测、冒烟测试与交叉构建
nix fmt                                 # gofmt + nixfmt
```

Linux 交叉构建（Zig CC）：`nix build .#portable-{linux,windows}-{amd64,arm64}`。

二进制缓存：`https://nix-cache.qaq.li/cpa-reductant`（`cpa-reductant:MMH53Hi2EWPzqIR73luxnwvuK/+Mixft1TToFSSILZo=`）。

### 脱离 Nix

需要 Go `1.26.10+`、C 编译器（`gcc`/`clang`）、`curl`、`tar`、`git`（可选 `jq`）。

```sh
bash scripts/build.sh                   # 执行 prepare.sh、注入 VERSION 并输出 dist/cpa-reductant.so
```

`prepare.sh` 环境变量：`MAGPIE_PATCHED_SRC`（软链已打补丁目录）或 `MAGPIE_SOURCE_CACHE`（本地未打补丁源码目录）。

## 测试与基准

```sh
go test -race ./internal/...
go test -run='^$' -bench=. -benchmem ./internal/engine ./internal/adapter
CPA_BIN=/path/to/cliproxyapi go test -v ./test/...
```

设置 `CPA_PLUGIN_PATH` 可在 `test/smoke_test.go` 中复用已编译的动态库。

## CI 与发布

- `ci.yml` — `nix flake check`、Linux/Windows 交叉构建、脱离 Nix 的 `scripts/build.sh` + `go vet`，以及 macOS（`amd64`/`arm64`）单测与 `.dylib` 构建。
- `upstream-watch.yml` — 周一/周四（或手动触发）巡检 `yetone/magpie` 与 `router-for-me/CLIProxyAPI`、试应用 `patches/magpie/*.patch`，并用最新 `nixpkgs` 的 `cliproxyapi` 试跑 `nix flake check`，自动维护 `upstream-sync` Issue。
- `release.yml` — 推送与 `VERSION` 一致的 `v*` 标签触发，发布 6 平台 zip 产物和 `checksums.txt` 到 GitHub Releases。

## 上游升级

### Magpie（`yetone/magpie`）

1. 更新 `sources.json` 中的 `magpie`（`version`、`rev`、`hash`）。
2. 删除 `.cache/magpie` 并执行 `bash scripts/prepare.sh`；若补丁冲突，解决后重新生成 `patches/magpie/*.patch`。
3. 核对上游 `internal/redact`（`Options`、`Categories`）与 `internal/pii/guard`（`PinnedFiles`/revision）变更并同步到 `internal/config/` 与 `internal/engine/`。
4. 若 `go.mod`/`go.sum` 变动，更新 `nix/package.nix` 的 `vendorHash`，运行 `nix flake check --print-build-logs`。

### CPA（`router-for-me/CLIProxyAPI`）

1. 执行 `bash scripts/prepare.sh`。
2. 执行 `go get github.com/router-for-me/CLIProxyAPI/v8@<tag> && go mod tidy`。
3. 核对 `sdk/translator`、`internal/constant` 协议变更（同步到 `internal/config/config.go`、`internal/adapter/cpa.go`）及 `sdk/pluginabi`、`sdk/pluginapi`、`sdk/cliproxy/executor` 的 ABI 变动。
4. 更新 `sources.json` 中的 `cliproxyapi`（`version`、`rev`、`hash`、`vendorHash`）及 `nix/package.nix` 的 `vendorHash`，运行 `nix flake check --print-build-logs`。
